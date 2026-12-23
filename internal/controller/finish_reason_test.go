package controller

import "testing"

func TestLastFinishReason(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"none", `{"choices":[{"delta":{"content":"hi"}}]}`, ""},
		{"null ignored", `"finish_reason":null`, ""},
		{"single stop", `data: {"choices":[{"finish_reason":"stop"}]}`, "stop"},
		{"tool_calls", `{"choices":[{"finish_reason":"tool_calls"}]}`, "tool_calls"},
		{
			"last wins",
			`{"finish_reason":null}` + "\n" + `{"finish_reason":"stop"}`,
			"stop",
		},
		{"spaced json", `"finish_reason" : "length"`, "length"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := lastFinishReason([]byte(c.in)); got != c.want {
				t.Errorf("lastFinishReason(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestIsResponsesDone(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"response completed", `{"type":"response.completed"}`, true},
		{"status completed", `{"status":"completed"}`, true},
		{"response failed", `{"type":"response.failed"}`, true},
		{"output text delta", `{"type":"response.output_text.delta"}`, false},
		{"chat finish_reason not responses", `data: {"choices":[{"finish_reason":"tool_calls"}]}`, false},
		{"empty", ``, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isResponsesDone([]byte(c.in)); got != c.want {
				t.Errorf("isResponsesDone(%q) = %v, want %v", c.in, got, c.want)
			}
		})
	}
}

func TestIsSessionDone(t *testing.T) {
	done := map[string]bool{
		"stop":           true,
		"length":         true,
		"content_filter": true,
		"tool_calls":     false,
		"":               false,
		"unknown":        false,
	}
	for fr, want := range done {
		if got := isSessionDone(fr); got != want {
			t.Errorf("isSessionDone(%q) = %v, want %v", fr, got, want)
		}
	}
}

func TestIsAnthropicDone(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"streamed end_turn", "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null}}\n\n", true},
		{"max_tokens", `{"stop_reason":"max_tokens"}`, true},
		{"stop_sequence", `{"stop_reason":"stop_sequence"}`, true},
		{"refusal", `{"stop_reason":"refusal"}`, true},
		{"tool_use holds the slot", `{"type":"message","stop_reason":"tool_use"}`, false},
		{"pause_turn holds the slot", `{"stop_reason":"pause_turn"}`, false},
		{"message_start null ignored", `{"type":"message_start","message":{"stop_reason":null}}`, false},
		{
			"last wins",
			`{"stop_reason":"end_turn"}` + "\n" + `{"stop_reason":"tool_use"}`,
			false,
		},
		{"empty", ``, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isAnthropicDone([]byte(c.in)); got != c.want {
				t.Errorf("isAnthropicDone(%q) = %v, want %v", c.in, got, c.want)
			}
		})
	}
}

// LM Studio's native /api/v1/chat runs its tools (MCP, plugins) server-side, so any
// complete response is a finished turn. It has no finish reason: the stream ends with
// a chat.end event, and the plain body carries the final stats block.
func TestIsNativeChatDone(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"streamed chat.end", "event: chat.end\ndata: {\"type\":\"chat.end\",\"result\":{\"output\":[]}}\n\n", true},
		{"non-streamed body", `{"model_instance_id":"m","output":[{"type":"message","content":"hi"}],"stats":{"input_tokens":3,"total_output_tokens":1}}`, true},
		{"chat.start only", "event: chat.start\ndata: {\"type\":\"chat.start\",\"model_instance_id\":\"m\"}\n\n", false},
		{"message delta", `data: {"type":"message.delta","content":"hi"}`, false},
		{"empty", ``, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isNativeChatDone([]byte(c.in)); got != c.want {
				t.Errorf("isNativeChatDone(%q) = %v, want %v", c.in, got, c.want)
			}
		})
	}
}

// The Ollama endpoints answer with NDJSON (or one JSON object): the turn is done on
// the final "done":true object, unless that object hands tool calls to the client.
func TestIsOllamaDone(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"final chunk", `{"message":{"content":"hi"},"done":false}` + "\n" + `{"done":true,"done_reason":"stop"}` + "\n", true},
		{"generate final chunk", `{"response":"","done":true,"done_reason":"length"}`, true},
		{"spaced json", `{"done" : true}`, true},
		{"tool calls hold the slot", `{"message":{"role":"assistant","tool_calls":[{"function":{"name":"f","arguments":{}}}]},"done":true,"done_reason":"stop"}`, false},
		{"tool calls in an earlier line only", `{"message":{"tool_calls":[{"function":{"name":"f"}}]},"done":false}` + "\n" + `{"done":true}`, true},
		{"not finished", `{"message":{"content":"hi"},"done":false}` + "\n", false},
		{"empty", ``, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isOllamaDone([]byte(c.in)); got != c.want {
				t.Errorf("isOllamaDone(%q) = %v, want %v", c.in, got, c.want)
			}
		})
	}
}
