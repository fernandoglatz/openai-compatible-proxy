package ollama

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// fakeClock returns start on the first call and advances by step on each call after,
// so durations in the final chunk are deterministic.
func fakeClock(start time.Time, step time.Duration) func() time.Time {
	current := start.Add(-step)
	return func() time.Time {
		current = current.Add(step)
		return current
	}
}

// sse joins OpenAI chunks into an SSE stream terminated by [DONE].
func sse(chunks ...string) string {
	var b strings.Builder
	for _, chunk := range chunks {
		b.WriteString("data: ")
		b.WriteString(chunk)
		b.WriteString("\n\n")
	}
	b.WriteString("data: [DONE]\n\n")
	return b.String()
}

// collect runs a converter over stream and returns every emitted chunk.
func collect(t *testing.T, converter *Converter, stream string) []Response {
	t.Helper()
	var emitted []Response
	err := converter.Stream(strings.NewReader(stream), func(chunk Response) error {
		emitted = append(emitted, chunk)
		return nil
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	return emitted
}

var start = time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

func TestChatStreamEmitsDeltasThenFinalChunk(t *testing.T) {
	converter := NewChatConverter("m", fakeClock(start, 100*time.Millisecond))
	stream := sse(
		`{"choices":[{"delta":{"role":"assistant","content":""}}]}`,
		`{"choices":[{"delta":{"content":"Hel"}}]}`,
		`{"choices":[{"delta":{"content":"lo"}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":12,"completion_tokens":2}}`,
	)

	emitted := collect(t, converter, stream)
	if len(emitted) != 3 {
		t.Fatalf("emitted %d chunks, want 2 deltas + final: %+v", len(emitted), emitted)
	}

	for i, want := range []string{"Hel", "lo"} {
		chunk := emitted[i]
		if chunk.Done || chunk.Message == nil || chunk.Message.Content != want || chunk.Message.Role != "assistant" {
			t.Errorf("chunk %d = %+v, want assistant delta %q", i, chunk, want)
		}
		if chunk.Model != "m" || chunk.CreatedAt == "" {
			t.Errorf("chunk %d missing model or created_at: %+v", i, chunk)
		}
	}

	final := emitted[2]
	if !final.Done || final.DoneReason != "stop" {
		t.Errorf("final = %+v, want done with done_reason stop", final)
	}
	if final.Message == nil || final.Message.Content != "" {
		t.Errorf("final message = %+v, want an empty assistant message", final.Message)
	}
	if final.PromptEvalCount != 12 || final.EvalCount != 2 {
		t.Errorf("counts = %d/%d, want 12/2 from usage", final.PromptEvalCount, final.EvalCount)
	}
	if final.TotalDuration <= 0 || final.PromptEvalDuration <= 0 || final.EvalDuration <= 0 {
		t.Errorf("durations = %d/%d/%d, want all positive", final.TotalDuration, final.PromptEvalDuration, final.EvalDuration)
	}
}

func TestChatAggregateReturnsOneCompleteResponse(t *testing.T) {
	converter := NewChatConverter("m", fakeClock(start, time.Millisecond))
	stream := sse(
		`{"choices":[{"delta":{"reasoning_content":"think "}}]}`,
		`{"choices":[{"delta":{"reasoning":"more"}}]}`,
		`{"choices":[{"delta":{"content":"Hi "}}]}`,
		`{"choices":[{"delta":{"content":"there"},"finish_reason":"length"}]}`,
	)

	final, err := converter.Aggregate(strings.NewReader(stream))
	if err != nil {
		t.Fatalf("Aggregate: %v", err)
	}
	if !final.Done || final.DoneReason != "length" {
		t.Errorf("final = %+v, want done with done_reason length", final)
	}
	if final.Message.Content != "Hi there" {
		t.Errorf("content = %q, want the whole text", final.Message.Content)
	}
	if final.Message.Thinking != "think more" {
		t.Errorf("thinking = %q, want both reasoning spellings joined", final.Message.Thinking)
	}
}

// Tool call arguments arrive as string fragments spread over several chunks; Ollama
// wants each call once, with its arguments as a JSON object.
func TestChatStreamAssemblesToolCallsIntoFinalChunk(t *testing.T) {
	converter := NewChatConverter("m", fakeClock(start, time.Millisecond))
	stream := sse(
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":""}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Paris\"}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_2","function":{"name":"get_time","arguments":"{}"}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
	)

	emitted := collect(t, converter, stream)
	final := emitted[len(emitted)-1]
	if !final.Done {
		t.Fatalf("last chunk not done: %+v", final)
	}
	if final.DoneReason != "stop" {
		t.Errorf("done_reason = %q, want stop (Ollama reports tool calls as stop)", final.DoneReason)
	}

	calls := final.Message.ToolCalls
	if len(calls) != 2 {
		t.Fatalf("got %d tool calls, want 2: %+v", len(calls), calls)
	}
	if calls[0].ID != "call_1" || calls[0].Function.Name != "get_weather" {
		t.Errorf("first call = %+v", calls[0])
	}
	var args map[string]string
	if err := json.Unmarshal(calls[0].Function.Arguments, &args); err != nil || args["city"] != "Paris" {
		t.Errorf("first call arguments = %s, want {\"city\":\"Paris\"}", calls[0].Function.Arguments)
	}
	if calls[1].Function.Name != "get_time" || string(calls[1].Function.Arguments) != "{}" {
		t.Errorf("second call = %+v", calls[1])
	}

	for _, chunk := range emitted[:len(emitted)-1] {
		if chunk.Message != nil && len(chunk.Message.ToolCalls) > 0 {
			t.Errorf("tool calls emitted before the final chunk: %+v", chunk)
		}
	}
}

// A model can emit arguments that are not valid JSON; Ollama clients require an
// object, so the call must still be delivered rather than failing the response.
func TestChatToolCallWithInvalidArgumentsBecomesEmptyObject(t *testing.T) {
	converter := NewChatConverter("m", fakeClock(start, time.Millisecond))
	stream := sse(
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c","function":{"name":"f","arguments":"{not json"}}]},"finish_reason":"tool_calls"}]}`,
	)

	final, err := converter.Aggregate(strings.NewReader(stream))
	if err != nil {
		t.Fatalf("Aggregate: %v", err)
	}
	if got := string(final.Message.ToolCalls[0].Function.Arguments); got != "{}" {
		t.Errorf("arguments = %s, want {}", got)
	}
}

func TestStreamReportsInBandUpstreamError(t *testing.T) {
	converter := NewChatConverter("m", fakeClock(start, time.Millisecond))
	stream := sse(
		`{"choices":[{"delta":{"content":"par"}}]}`,
		`{"error":{"message":"Model unloaded","type":"server_error"}}`,
	)

	err := converter.Stream(strings.NewReader(stream), func(Response) error { return nil })
	var upstreamErr *UpstreamError
	if !errors.As(err, &upstreamErr) || upstreamErr.Message != "Model unloaded" {
		t.Errorf("err = %v, want an UpstreamError carrying the message", err)
	}
}

func TestStreamPropagatesEmitError(t *testing.T) {
	converter := NewChatConverter("m", fakeClock(start, time.Millisecond))
	stream := sse(`{"choices":[{"delta":{"content":"hi"}}]}`)
	clientGone := errors.New("client gone")

	err := converter.Stream(strings.NewReader(stream), func(Response) error { return clientGone })
	if !errors.Is(err, clientGone) {
		t.Errorf("err = %v, want the emit error", err)
	}
}

// A stream that ends without [DONE] or a finish_reason was cut off: reporting it as a
// clean "done" would hide a truncated answer.
func TestStreamTruncatedWithoutFinishIsAnError(t *testing.T) {
	converter := NewChatConverter("m", fakeClock(start, time.Millisecond))
	truncated := "data: " + `{"choices":[{"delta":{"content":"hal"}}]}` + "\n\n"

	if _, err := converter.Aggregate(strings.NewReader(truncated)); err == nil {
		t.Error("Aggregate accepted a stream with no finish_reason and no [DONE]")
	}
}

func TestStreamSkipsCommentsAndBlankLines(t *testing.T) {
	converter := NewChatConverter("m", fakeClock(start, time.Millisecond))
	stream := ": keep-alive\n\n" + sse(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`)

	final, err := converter.Aggregate(strings.NewReader(stream))
	if err != nil {
		t.Fatalf("Aggregate: %v", err)
	}
	if final.Message.Content != "ok" {
		t.Errorf("content = %q, want ok", final.Message.Content)
	}
}

func TestGenerateStreamUsesResponseField(t *testing.T) {
	converter := NewGenerateConverter("m", fakeClock(start, time.Millisecond))
	stream := sse(
		`{"choices":[{"delta":{"reasoning_content":"hmm"}}]}`,
		`{"choices":[{"delta":{"content":"Blue"}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
	)

	emitted := collect(t, converter, stream)
	if len(emitted) != 3 {
		t.Fatalf("emitted %d chunks, want thinking + text + final: %+v", len(emitted), emitted)
	}
	if emitted[0].Thinking != "hmm" || emitted[0].Response == nil || *emitted[0].Response != "" {
		t.Errorf("thinking chunk = %+v", emitted[0])
	}
	if emitted[1].Response == nil || *emitted[1].Response != "Blue" || emitted[1].Message != nil {
		t.Errorf("text chunk = %+v, want response \"Blue\" and no message", emitted[1])
	}
	final := emitted[2]
	if !final.Done || final.DoneReason != "stop" || final.Response == nil || *final.Response != "" {
		t.Errorf("final = %+v", final)
	}
}

// Every /api/generate chunk carries "response", even when empty: clients index it.
func TestGenerateChunksAlwaysSerializeResponse(t *testing.T) {
	converter := NewGenerateConverter("m", fakeClock(start, time.Millisecond))
	emitted := collect(t, converter, sse(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`))

	encoded, _ := json.Marshal(emitted[len(emitted)-1])
	if !strings.Contains(string(encoded), `"response":""`) {
		t.Errorf("final chunk %s lacks an empty response field", encoded)
	}
	if strings.Contains(string(encoded), `"message"`) {
		t.Errorf("generate chunk %s carries a chat message", encoded)
	}
}

func TestGenerateAggregateFromRawCompletions(t *testing.T) {
	converter := NewGenerateConverter("m", fakeClock(start, time.Millisecond))
	stream := sse(
		`{"choices":[{"text":"Once "}]}`,
		`{"choices":[{"text":"upon","finish_reason":"length"}]}`,
	)

	final, err := converter.Aggregate(strings.NewReader(stream))
	if err != nil {
		t.Fatalf("Aggregate: %v", err)
	}
	if final.Response == nil || *final.Response != "Once upon" || final.DoneReason != "length" {
		t.Errorf("final = %+v, want response \"Once upon\" and done_reason length", final)
	}
}

func TestLoadResponse(t *testing.T) {
	response := LoadResponse("m", start)
	encoded, _ := json.Marshal(response)
	got := string(encoded)

	for _, want := range []string{`"done":true`, `"done_reason":"load"`, `"response":""`, `"model":"m"`} {
		if !strings.Contains(got, want) {
			t.Errorf("load response %s lacks %s", got, want)
		}
	}
}

func TestErrorMessageFromUpstreamBody(t *testing.T) {
	cases := map[string]string{
		`{"error":{"message":"model not found"}}`: "model not found",
		`{"error":"bad request"}`:                 "bad request",
		`not json at all`:                         "not json at all",
		``:                                        "upstream error",
	}
	for body, want := range cases {
		if got := ErrorMessage([]byte(body)); got != want {
			t.Errorf("ErrorMessage(%q) = %q, want %q", body, got, want)
		}
	}
}
