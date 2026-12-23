package ollama

import (
	"encoding/json"
	"reflect"
	"testing"
)

// decode parses an upstream body built by the translator into a generic map.
func decode(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("translator produced invalid JSON: %v\n%s", err, body)
	}
	return out
}

func parseChatRequest(t *testing.T, raw string) ChatRequest {
	t.Helper()
	var req ChatRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatalf("parse chat request: %v", err)
	}
	return req
}

func TestBuildChatCompletionAlwaysStreamsUpstreamWithUsage(t *testing.T) {
	req := parseChatRequest(t, `{"model":"qwen/qwen3-8b","stream":false,"messages":[{"role":"user","content":"hi"}]}`)

	body, err := BuildChatCompletion(req)
	if err != nil {
		t.Fatalf("BuildChatCompletion: %v", err)
	}
	out := decode(t, body)

	if out["stream"] != true {
		t.Errorf("stream = %v, want true: non-streamed Ollama calls are aggregated from the upstream stream", out["stream"])
	}
	if opts, _ := out["stream_options"].(map[string]any); opts["include_usage"] != true {
		t.Errorf("stream_options = %v, want include_usage true for the eval counts", out["stream_options"])
	}
	if out["model"] != "qwen/qwen3-8b" {
		t.Errorf("model = %v, want qwen/qwen3-8b", out["model"])
	}
}

// Ollama clients often normalize a bare name to name:latest; LM Studio ids carry no tag.
func TestBuildChatCompletionStripsLatestTag(t *testing.T) {
	req := parseChatRequest(t, `{"model":"google/gemma-3-4b:latest","messages":[{"role":"user","content":"hi"}]}`)

	body, _ := BuildChatCompletion(req)
	if got := decode(t, body)["model"]; got != "google/gemma-3-4b" {
		t.Errorf("model = %v, want the :latest tag stripped", got)
	}
}

func TestBuildChatCompletionMapsOptions(t *testing.T) {
	req := parseChatRequest(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],
		"options":{"temperature":0.2,"top_p":0.9,"top_k":40,"min_p":0.05,"num_predict":128,
		"stop":["</s>"],"seed":7,"repeat_penalty":1.1,"presence_penalty":0.5,"frequency_penalty":0.3,"num_ctx":8192}}`)

	body, _ := BuildChatCompletion(req)
	out := decode(t, body)

	want := map[string]any{
		"temperature":       0.2,
		"top_p":             0.9,
		"top_k":             float64(40),
		"min_p":             0.05,
		"max_tokens":        float64(128),
		"seed":              float64(7),
		"repeat_penalty":    1.1,
		"presence_penalty":  0.5,
		"frequency_penalty": 0.3,
	}
	for key, value := range want {
		if out[key] != value {
			t.Errorf("%s = %v, want %v", key, out[key], value)
		}
	}
	if !reflect.DeepEqual(out["stop"], []any{"</s>"}) {
		t.Errorf("stop = %v, want [</s>]", out["stop"])
	}
	if _, present := out["num_ctx"]; present {
		t.Error("num_ctx leaked upstream; LM Studio sets context length at load time")
	}
}

// num_predict -1 means "no limit" in Ollama; forwarding it as max_tokens would be invalid.
func TestBuildChatCompletionIgnoresUnlimitedNumPredict(t *testing.T) {
	req := parseChatRequest(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],"options":{"num_predict":-1}}`)

	body, _ := BuildChatCompletion(req)
	if _, present := decode(t, body)["max_tokens"]; present {
		t.Error("max_tokens set for num_predict -1, want it omitted")
	}
}

func TestBuildChatCompletionConvertsImagesToDataURLs(t *testing.T) {
	req := parseChatRequest(t, `{"model":"m","messages":[{"role":"user","content":"what is this?","images":["iVBORw0KGgo=","/9j/4AAQ"]}]}`)

	body, _ := BuildChatCompletion(req)
	messages := decode(t, body)["messages"].([]any)
	content, ok := messages[0].(map[string]any)["content"].([]any)
	if !ok {
		t.Fatalf("content = %v, want an array of parts", messages[0])
	}
	if len(content) != 3 {
		t.Fatalf("got %d parts, want text + 2 images", len(content))
	}

	text := content[0].(map[string]any)
	if text["type"] != "text" || text["text"] != "what is this?" {
		t.Errorf("first part = %v, want the text", text)
	}

	png := content[1].(map[string]any)["image_url"].(map[string]any)["url"]
	if png != "data:image/png;base64,iVBORw0KGgo=" {
		t.Errorf("png url = %v", png)
	}
	jpeg := content[2].(map[string]any)["image_url"].(map[string]any)["url"]
	if jpeg != "data:image/jpeg;base64,/9j/4AAQ" {
		t.Errorf("jpeg url = %v", jpeg)
	}
}

// Ollama sends tool arguments as an object and identifies a tool result by name;
// OpenAI wants arguments as a JSON string and a tool_call_id on the result.
func TestBuildChatCompletionTranslatesToolRoundTrip(t *testing.T) {
	req := parseChatRequest(t, `{"model":"m","messages":[
		{"role":"user","content":"weather in Paris and Rome?"},
		{"role":"assistant","content":"","tool_calls":[
			{"function":{"name":"get_weather","arguments":{"city":"Paris"}}},
			{"function":{"name":"get_weather","arguments":{"city":"Rome"}}}]},
		{"role":"tool","tool_name":"get_weather","content":"18C"},
		{"role":"tool","tool_name":"get_weather","content":"24C"}],
		"tools":[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object"}}}]}`)

	body, err := BuildChatCompletion(req)
	if err != nil {
		t.Fatalf("BuildChatCompletion: %v", err)
	}
	out := decode(t, body)
	messages := out["messages"].([]any)

	assistant := messages[1].(map[string]any)
	calls := assistant["tool_calls"].([]any)
	if len(calls) != 2 {
		t.Fatalf("got %d tool calls, want 2", len(calls))
	}
	first := calls[0].(map[string]any)
	if first["type"] != "function" {
		t.Errorf("tool call type = %v, want function", first["type"])
	}
	fn := first["function"].(map[string]any)
	if fn["name"] != "get_weather" || fn["arguments"] != `{"city":"Paris"}` {
		t.Errorf("function = %v, want name and stringified arguments", fn)
	}
	firstID, _ := first["id"].(string)
	secondID, _ := calls[1].(map[string]any)["id"].(string)
	if firstID == "" || secondID == "" || firstID == secondID {
		t.Fatalf("tool call ids = %q, %q, want two distinct ids", firstID, secondID)
	}

	if got := messages[2].(map[string]any)["tool_call_id"]; got != firstID {
		t.Errorf("first tool result tool_call_id = %v, want %v", got, firstID)
	}
	if got := messages[3].(map[string]any)["tool_call_id"]; got != secondID {
		t.Errorf("second tool result tool_call_id = %v, want %v", got, secondID)
	}

	tools := out["tools"].([]any)
	if len(tools) != 1 {
		t.Errorf("tools = %v, want them passed through", out["tools"])
	}
}

// A tool call id the client already holds must be kept, so its result still matches.
func TestBuildChatCompletionKeepsClientToolCallIDs(t *testing.T) {
	req := parseChatRequest(t, `{"model":"m","messages":[
		{"role":"assistant","tool_calls":[{"id":"call_abc","function":{"name":"f","arguments":{}}}]},
		{"role":"tool","tool_name":"f","content":"ok"}]}`)

	body, _ := BuildChatCompletion(req)
	messages := decode(t, body)["messages"].([]any)

	call := messages[0].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	if call["id"] != "call_abc" {
		t.Errorf("id = %v, want call_abc", call["id"])
	}
	if fn := call["function"].(map[string]any); fn["arguments"] != "{}" {
		t.Errorf("arguments = %v, want {}", fn["arguments"])
	}
	if got := messages[1].(map[string]any)["tool_call_id"]; got != "call_abc" {
		t.Errorf("tool_call_id = %v, want call_abc", got)
	}
}

func TestBuildChatCompletionMapsFormat(t *testing.T) {
	jsonMode := parseChatRequest(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],"format":"json"}`)
	body, _ := BuildChatCompletion(jsonMode)
	format := decode(t, body)["response_format"].(map[string]any)
	if format["type"] != "json_schema" {
		t.Errorf("format json: response_format = %v, want a json_schema", format)
	}

	schemaMode := parseChatRequest(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],
		"format":{"type":"object","properties":{"age":{"type":"integer"}}}}`)
	body, _ = BuildChatCompletion(schemaMode)
	format = decode(t, body)["response_format"].(map[string]any)
	schema := format["json_schema"].(map[string]any)["schema"].(map[string]any)
	if _, ok := schema["properties"].(map[string]any)["age"]; !ok {
		t.Errorf("schema = %v, want the client's schema forwarded", schema)
	}

	none := parseChatRequest(t, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	body, _ = BuildChatCompletion(none)
	if _, present := decode(t, body)["response_format"]; present {
		t.Error("response_format set without a format")
	}
}

func TestBuildChatCompletionRejectsMissingModel(t *testing.T) {
	req := parseChatRequest(t, `{"messages":[{"role":"user","content":"hi"}]}`)
	if _, err := BuildChatCompletion(req); err == nil {
		t.Error("BuildChatCompletion accepted a request without a model")
	}
}

func TestBuildChatCompletionRejectsInvalidFormat(t *testing.T) {
	req := parseChatRequest(t, `{"model":"m","messages":[],"format":"yaml"}`)
	if _, err := BuildChatCompletion(req); err == nil {
		t.Error("BuildChatCompletion accepted format \"yaml\"")
	}
}

func parseGenerateRequest(t *testing.T, raw string) GenerateRequest {
	t.Helper()
	var req GenerateRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatalf("parse generate request: %v", err)
	}
	return req
}

func TestBuildGenerateUsesChatWithSystemAndPrompt(t *testing.T) {
	req := parseGenerateRequest(t, `{"model":"m","system":"be brief","prompt":"why is the sky blue?","images":["iVBORw0KGgo="],"options":{"temperature":0}}`)

	path, body, err := BuildGenerate(req)
	if err != nil {
		t.Fatalf("BuildGenerate: %v", err)
	}
	if path != ChatCompletionsPath {
		t.Errorf("path = %q, want %q", path, ChatCompletionsPath)
	}

	out := decode(t, body)
	messages := out["messages"].([]any)
	if len(messages) != 2 {
		t.Fatalf("got %d messages, want system + user", len(messages))
	}
	if system := messages[0].(map[string]any); system["role"] != "system" || system["content"] != "be brief" {
		t.Errorf("system message = %v", system)
	}
	user := messages[1].(map[string]any)
	if parts, ok := user["content"].([]any); !ok || len(parts) != 2 {
		t.Errorf("user content = %v, want text + image parts", user["content"])
	}
	if out["temperature"] != float64(0) {
		t.Errorf("temperature = %v, want 0 kept (zero is a real value)", out["temperature"])
	}
	if out["stream"] != true {
		t.Errorf("stream = %v, want true", out["stream"])
	}
}

// raw mode bypasses the chat template, which only the plain completions endpoint does.
func TestBuildGenerateRawUsesCompletions(t *testing.T) {
	req := parseGenerateRequest(t, `{"model":"m","prompt":"[INST] hi [/INST]","raw":true,"options":{"num_predict":16}}`)

	path, body, err := BuildGenerate(req)
	if err != nil {
		t.Fatalf("BuildGenerate: %v", err)
	}
	if path != CompletionsPath {
		t.Errorf("path = %q, want %q", path, CompletionsPath)
	}

	out := decode(t, body)
	if out["prompt"] != "[INST] hi [/INST]" {
		t.Errorf("prompt = %v, want it verbatim", out["prompt"])
	}
	if _, present := out["messages"]; present {
		t.Error("raw request was sent with chat messages")
	}
	if out["max_tokens"] != float64(16) {
		t.Errorf("max_tokens = %v, want 16", out["max_tokens"])
	}
}

func TestBuildGenerateRejectsMissingModel(t *testing.T) {
	if _, _, err := BuildGenerate(parseGenerateRequest(t, `{"prompt":"hi"}`)); err == nil {
		t.Error("BuildGenerate accepted a request without a model")
	}
}

func TestIsLoadOnlyGenerate(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{`{"model":"m"}`, true},
		{`{"model":"m","prompt":""}`, true},
		{`{"model":"m","prompt":"hi"}`, false},
		{`{"model":"m","images":["iVBORw0KGgo="]}`, false},
	}
	for _, c := range cases {
		if got := parseGenerateRequest(t, c.raw).IsLoadOnly(); got != c.want {
			t.Errorf("IsLoadOnly(%s) = %v, want %v", c.raw, got, c.want)
		}
	}
}

func TestChatRequestStreamsByDefault(t *testing.T) {
	cases := map[string]bool{
		`{"model":"m"}`:                true,
		`{"model":"m","stream":true}`:  true,
		`{"model":"m","stream":false}`: false,
	}
	for raw, want := range cases {
		if got := parseChatRequest(t, raw).IsStreaming(); got != want {
			t.Errorf("IsStreaming(%s) = %v, want %v", raw, got, want)
		}
		if got := parseGenerateRequest(t, raw).IsStreaming(); got != want {
			t.Errorf("generate IsStreaming(%s) = %v, want %v", raw, got, want)
		}
	}
}

// Tool results can come back in a different order than the calls: the name, not the
// position, decides which call a result answers.
func TestBuildChatCompletionMatchesToolResultsByName(t *testing.T) {
	req := parseChatRequest(t, `{"model":"m","messages":[
		{"role":"assistant","tool_calls":[
			{"function":{"name":"get_weather","arguments":{}}},
			{"function":{"name":"get_time","arguments":{}}}]},
		{"role":"tool","tool_name":"get_time","content":"10:00"},
		{"role":"tool","tool_name":"get_weather","content":"18C"}]}`)

	body, _ := BuildChatCompletion(req)
	messages := decode(t, body)["messages"].([]any)
	calls := messages[0].(map[string]any)["tool_calls"].([]any)
	weatherID := calls[0].(map[string]any)["id"]
	timeID := calls[1].(map[string]any)["id"]

	if got := messages[1].(map[string]any)["tool_call_id"]; got != timeID {
		t.Errorf("get_time result tool_call_id = %v, want %v", got, timeID)
	}
	if got := messages[2].(map[string]any)["tool_call_id"]; got != weatherID {
		t.Errorf("get_weather result tool_call_id = %v, want %v", got, weatherID)
	}
}
