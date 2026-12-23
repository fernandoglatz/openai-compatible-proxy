package ollama

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"strings"
	"time"
)

// Response is one Ollama response object: a streamed NDJSON chunk or the single
// body of a non-streamed call. Chat responses carry Message; generate responses
// carry Response (always serialized, even when empty) and a top-level Thinking.
type Response struct {
	Model              string           `json:"model"`
	CreatedAt          string           `json:"created_at"`
	Message            *ResponseMessage `json:"message,omitempty"`
	Response           *string          `json:"response,omitempty"`
	Thinking           string           `json:"thinking,omitempty"`
	Done               bool             `json:"done"`
	DoneReason         string           `json:"done_reason,omitempty"`
	TotalDuration      int64            `json:"total_duration,omitempty"`
	LoadDuration       int64            `json:"load_duration,omitempty"`
	PromptEvalCount    int              `json:"prompt_eval_count,omitempty"`
	PromptEvalDuration int64            `json:"prompt_eval_duration,omitempty"`
	EvalCount          int              `json:"eval_count,omitempty"`
	EvalDuration       int64            `json:"eval_duration,omitempty"`
}

// ResponseMessage is the assistant message of a chat response.
type ResponseMessage struct {
	Role      string     `json:"role"`
	Content   string     `json:"content"`
	Thinking  string     `json:"thinking,omitempty"`
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
}

// UpstreamError is an error LM Studio reported inside its stream.
type UpstreamError struct {
	Message string
}

func (err *UpstreamError) Error() string {
	return "upstream error: " + err.Message
}

// errTruncated reports a stream that ended with neither a finish_reason nor [DONE].
var errTruncated = errors.New("upstream stream ended before the response completed")

// openAIChunk is the subset of an OpenAI streaming chunk the converter reads, for
// both /v1/chat/completions (delta) and /v1/completions (text).
type openAIChunk struct {
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		Text         string  `json:"text"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
	Error json.RawMessage `json:"error"`
}

// partialCall accumulates one tool call whose arguments arrive in fragments.
type partialCall struct {
	index     int
	id        string
	name      string
	arguments strings.Builder
}

// Converter turns one OpenAI-compatible SSE stream into Ollama responses. Use a new
// Converter per request.
type Converter struct {
	model    string
	generate bool
	now      func() time.Time

	start      time.Time
	firstToken time.Time

	content  strings.Builder
	thinking strings.Builder
	calls    map[int]*partialCall

	finishReason     string
	finished         bool
	promptTokens     int
	completionTokens int
}

// NewChatConverter converts for /api/chat. now is the clock (time.Now in production).
func NewChatConverter(model string, now func() time.Time) *Converter {
	return newConverter(model, false, now)
}

// NewGenerateConverter converts for /api/generate.
func NewGenerateConverter(model string, now func() time.Time) *Converter {
	return newConverter(model, true, now)
}

func newConverter(model string, generate bool, now func() time.Time) *Converter {
	return &Converter{
		model:    model,
		generate: generate,
		now:      now,
		start:    now(),
		calls:    map[int]*partialCall{},
	}
}

// Stream emits one Ollama chunk per content or thinking delta, then the final
// "done" chunk carrying tool calls and timings. An error from emit (the client went
// away) stops the stream and is returned.
func (converter *Converter) Stream(upstream io.Reader, emit func(Response) error) error {
	err := converter.consume(upstream, func(content string, thinking string) error {
		return emit(converter.delta(content, thinking))
	})
	if err != nil {
		return err
	}

	return emit(converter.final(false))
}

// Aggregate reads the whole stream and returns one complete Ollama response.
func (converter *Converter) Aggregate(upstream io.Reader) (Response, error) {
	if err := converter.consume(upstream, nil); err != nil {
		return Response{}, err
	}

	return converter.final(true), nil
}

// consume parses the SSE stream, accumulating text, tool calls and usage, and calls
// onDelta (when set) for every chunk that carries text.
func (converter *Converter) consume(upstream io.Reader, onDelta func(content string, thinking string) error) error {
	reader := bufio.NewReader(upstream)

	for {
		line, readErr := reader.ReadBytes('\n')
		if err := converter.handleLine(bytes.TrimSpace(line), onDelta); err != nil {
			return err
		}
		if converter.finished && bytes.Equal(bytes.TrimSpace(line), []byte("data: [DONE]")) {
			return nil
		}

		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return readErr
		}
	}

	if !converter.finished {
		return errTruncated
	}
	return nil
}

func (converter *Converter) handleLine(line []byte, onDelta func(string, string) error) error {
	payload, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok {
		// Blank separators, ": comment" keep-alives and event:/id: fields carry no data.
		return nil
	}
	payload = bytes.TrimSpace(payload)

	if bytes.Equal(payload, []byte("[DONE]")) {
		converter.finished = true
		return nil
	}

	var chunk openAIChunk
	if err := json.Unmarshal(payload, &chunk); err != nil {
		return errors.New("invalid upstream chunk: " + err.Error())
	}

	if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
		return &UpstreamError{Message: errorText(chunk.Error)}
	}

	if chunk.Usage != nil {
		converter.promptTokens = chunk.Usage.PromptTokens
		converter.completionTokens = chunk.Usage.CompletionTokens
	}

	for _, choice := range chunk.Choices {
		content := choice.Delta.Content + choice.Text
		thinking := choice.Delta.ReasoningContent + choice.Delta.Reasoning

		for _, call := range choice.Delta.ToolCalls {
			converter.markFirstToken()
			partial, exists := converter.calls[call.Index]
			if !exists {
				partial = &partialCall{index: call.Index}
				converter.calls[call.Index] = partial
			}
			if call.ID != "" {
				partial.id = call.ID
			}
			if call.Function.Name != "" {
				partial.name = call.Function.Name
			}
			partial.arguments.WriteString(call.Function.Arguments)
		}

		if choice.FinishReason != nil && *choice.FinishReason != "" {
			converter.finishReason = *choice.FinishReason
			converter.finished = true
		}

		if content == "" && thinking == "" {
			continue
		}

		converter.markFirstToken()
		converter.content.WriteString(content)
		converter.thinking.WriteString(thinking)

		if onDelta != nil {
			if err := onDelta(content, thinking); err != nil {
				return err
			}
		}
	}

	return nil
}

func (converter *Converter) markFirstToken() {
	if converter.firstToken.IsZero() {
		converter.firstToken = converter.now()
	}
}

// delta builds a non-final chunk carrying one fragment of text or thinking.
func (converter *Converter) delta(content string, thinking string) Response {
	response := Response{
		Model:     converter.model,
		CreatedAt: converter.now().UTC().Format(time.RFC3339Nano),
	}

	if converter.generate {
		response.Response = &content
		response.Thinking = thinking
	} else {
		response.Message = &ResponseMessage{Role: "assistant", Content: content, Thinking: thinking}
	}

	return response
}

// final builds the "done" response. Streamed, its text is empty (the deltas already
// carried it); aggregated, it holds the whole text. Tool calls are always attached
// here, once, with their arguments assembled.
func (converter *Converter) final(aggregate bool) Response {
	end := converter.now()

	content, thinking := "", ""
	if aggregate {
		content, thinking = converter.content.String(), converter.thinking.String()
	}

	response := converter.delta(content, thinking)
	response.CreatedAt = end.UTC().Format(time.RFC3339Nano)
	response.Done = true
	response.DoneReason = doneReason(converter.finishReason)

	if !converter.generate {
		response.Message.ToolCalls = converter.toolCalls()
	}

	firstToken := converter.firstToken
	if firstToken.IsZero() {
		firstToken = end
	}
	response.TotalDuration = end.Sub(converter.start).Nanoseconds()
	response.PromptEvalDuration = firstToken.Sub(converter.start).Nanoseconds()
	response.EvalDuration = end.Sub(firstToken).Nanoseconds()
	response.PromptEvalCount = converter.promptTokens
	response.EvalCount = converter.completionTokens

	return response
}

// toolCalls returns the assembled calls in index order. Arguments that are not a
// JSON object become {}: Ollama clients require an object, and dropping the call
// would hide that the model tried to use a tool.
func (converter *Converter) toolCalls() []ToolCall {
	if len(converter.calls) == 0 {
		return nil
	}

	indexes := make([]int, 0, len(converter.calls))
	for index := range converter.calls {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)

	calls := make([]ToolCall, 0, len(indexes))
	for _, index := range indexes {
		partial := converter.calls[index]

		arguments := json.RawMessage(strings.TrimSpace(partial.arguments.String()))
		if !json.Valid(arguments) || !bytes.HasPrefix(arguments, []byte("{")) {
			arguments = json.RawMessage("{}")
		}

		calls = append(calls, ToolCall{
			ID:       partial.id,
			Function: ToolCallFunction{Name: partial.name, Arguments: arguments},
		})
	}

	return calls
}

// doneReason maps an OpenAI finish_reason to Ollama's done_reason. Ollama reports a
// turn that ends in tool calls as "stop", with the calls in the message.
func doneReason(finishReason string) string {
	if finishReason == "length" {
		return "length"
	}
	return "stop"
}

// LoadResponse answers an /api/generate call with an empty prompt, which Ollama
// treats as a request to load the model. LM Studio loads on first use, so there is
// nothing to forward.
func LoadResponse(model string, now time.Time) Response {
	empty := ""
	return Response{
		Model:      model,
		CreatedAt:  now.UTC().Format(time.RFC3339Nano),
		Response:   &empty,
		Done:       true,
		DoneReason: "load",
	}
}

// ErrorMessage extracts a readable message from an upstream error body, which may be
// {"error":{"message":...}}, {"error":"..."} or plain text.
func ErrorMessage(body []byte) string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return "upstream error"
	}

	var envelope struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(trimmed, &envelope); err == nil && len(envelope.Error) > 0 {
		return errorText(envelope.Error)
	}

	return string(trimmed)
}

// errorText reads an "error" value that is either a string or an object with message.
func errorText(raw json.RawMessage) string {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}

	var object struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &object); err == nil && object.Message != "" {
		return object.Message
	}

	return string(raw)
}
