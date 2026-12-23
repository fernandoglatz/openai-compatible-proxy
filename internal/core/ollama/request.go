// Package ollama translates the Ollama generation API (/api/chat, /api/generate) to
// LM Studio's OpenAI-compatible endpoints and back. It is pure: no HTTP, no config,
// so every mapping can be tested on its own.
package ollama

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Upstream paths the translated requests are sent to.
const (
	ChatCompletionsPath = "/v1/chat/completions"
	CompletionsPath     = "/v1/completions"
)

// ChatRequest is the body of Ollama's POST /api/chat.
type ChatRequest struct {
	Model    string          `json:"model"`
	Messages []Message       `json:"messages"`
	Tools    json.RawMessage `json:"tools,omitempty"`
	Format   json.RawMessage `json:"format,omitempty"`
	Options  Options         `json:"options,omitempty"`
	Stream   *bool           `json:"stream,omitempty"`
}

// GenerateRequest is the body of Ollama's POST /api/generate.
type GenerateRequest struct {
	Model   string          `json:"model"`
	Prompt  string          `json:"prompt"`
	System  string          `json:"system,omitempty"`
	Images  []string        `json:"images,omitempty"`
	Format  json.RawMessage `json:"format,omitempty"`
	Options Options         `json:"options,omitempty"`
	Stream  *bool           `json:"stream,omitempty"`
	Raw     bool            `json:"raw,omitempty"`
}

// Message is one chat message in the Ollama format.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	Thinking   string     `json:"thinking,omitempty"`
	Images     []string   `json:"images,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolName   string     `json:"tool_name,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

// ToolCall is a function call in the Ollama format: arguments are a JSON object.
type ToolCall struct {
	ID       string           `json:"id,omitempty"`
	Function ToolCallFunction `json:"function"`
}

// ToolCallFunction names the called function and carries its arguments object.
type ToolCallFunction struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// Options holds Ollama's model options. Values stay raw so numbers are forwarded
// exactly as the client wrote them.
type Options map[string]json.RawMessage

// IsStreaming reports whether the client wants NDJSON chunks. Ollama streams unless
// the request says "stream": false.
func (req ChatRequest) IsStreaming() bool {
	return req.Stream == nil || *req.Stream
}

// IsStreaming reports whether the client wants NDJSON chunks.
func (req GenerateRequest) IsStreaming() bool {
	return req.Stream == nil || *req.Stream
}

// IsLoadOnly reports whether the request only asks Ollama to load the model: an
// empty prompt with no images generates nothing.
func (req GenerateRequest) IsLoadOnly() bool {
	return req.Prompt == "" && len(req.Images) == 0
}

// optionMapping lists the Ollama options forwarded as-is to the OpenAI-compatible
// body. LM Studio accepts top_k, min_p and repeat_penalty as extensions. num_ctx is
// absent on purpose: LM Studio fixes the context length when it loads a model.
var optionMapping = map[string]string{
	"temperature":       "temperature",
	"top_p":             "top_p",
	"top_k":             "top_k",
	"min_p":             "min_p",
	"stop":              "stop",
	"seed":              "seed",
	"repeat_penalty":    "repeat_penalty",
	"presence_penalty":  "presence_penalty",
	"frequency_penalty": "frequency_penalty",
}

// BuildChatCompletion translates an Ollama chat request into a body for
// /v1/chat/completions. The upstream is always streamed: a non-streamed Ollama
// response is aggregated from the stream, so both paths share one parser.
func BuildChatCompletion(req ChatRequest) ([]byte, error) {
	if req.Model == "" {
		return nil, errors.New("model is required")
	}

	body, err := baseBody(req.Model, req.Options, req.Format)
	if err != nil {
		return nil, err
	}

	body["messages"] = convertMessages(req.Messages)
	if len(req.Tools) > 0 && string(req.Tools) != "null" {
		// Ollama tool definitions already use the OpenAI function schema.
		body["tools"] = req.Tools
	}

	return json.Marshal(body)
}

// BuildGenerate translates an Ollama generate request, returning the upstream path
// and body. A raw request skips the chat template, which only /v1/completions does;
// any other request becomes a chat with an optional system message.
func BuildGenerate(req GenerateRequest) (string, []byte, error) {
	if req.Model == "" {
		return "", nil, errors.New("model is required")
	}

	body, err := baseBody(req.Model, req.Options, req.Format)
	if err != nil {
		return "", nil, err
	}

	if req.Raw {
		body["prompt"] = req.Prompt
		encoded, err := json.Marshal(body)
		return CompletionsPath, encoded, err
	}

	messages := make([]map[string]any, 0, 2)
	if req.System != "" {
		messages = append(messages, map[string]any{"role": "system", "content": req.System})
	}
	messages = append(messages, map[string]any{
		"role":    "user",
		"content": messageContent(req.Prompt, req.Images),
	})
	body["messages"] = messages

	encoded, err := json.Marshal(body)
	return ChatCompletionsPath, encoded, err
}

// baseBody builds the fields shared by chat and generate: model, streaming, options
// and structured output.
func baseBody(model string, options Options, format json.RawMessage) (map[string]any, error) {
	body := map[string]any{
		"model":          strings.TrimSuffix(model, ":latest"),
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
	}

	for ollamaKey, openAIKey := range optionMapping {
		if value, ok := options[ollamaKey]; ok {
			body[openAIKey] = value
		}
	}

	// num_predict <= 0 means "no limit" (-1) or "fill the context" (-2) in Ollama:
	// neither is a valid max_tokens, so only a positive limit is forwarded.
	if raw, ok := options["num_predict"]; ok {
		var limit int
		if err := json.Unmarshal(raw, &limit); err == nil && limit > 0 {
			body["max_tokens"] = limit
		}
	}

	responseFormat, err := convertFormat(format)
	if err != nil {
		return nil, err
	}
	if responseFormat != nil {
		body["response_format"] = responseFormat
	}

	return body, nil
}

// convertFormat maps Ollama's format ("json" or a JSON schema object) to an
// OpenAI response_format. LM Studio implements structured output via json_schema,
// so plain JSON mode becomes a schema that accepts any object.
func convertFormat(format json.RawMessage) (map[string]any, error) {
	trimmed := strings.TrimSpace(string(format))
	if trimmed == "" || trimmed == "null" || trimmed == `""` {
		return nil, nil
	}

	var schema json.RawMessage
	switch {
	case trimmed == `"json"`:
		schema = json.RawMessage(`{"type":"object"}`)
	case strings.HasPrefix(trimmed, "{"):
		schema = format
	default:
		return nil, fmt.Errorf("invalid format %s: want \"json\" or a JSON schema object", trimmed)
	}

	return map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{
			"name":   "response",
			"schema": schema,
		},
	}, nil
}

// pendingCall is an assistant tool call still waiting for its tool result.
type pendingCall struct {
	id   string
	name string
}

// convertMessages maps Ollama messages to OpenAI ones. Ollama ties a tool result to
// its call by function name, while OpenAI needs the call's id: calls without an id
// get a generated one, and each tool result takes the id of the earliest unanswered
// call with the same name.
func convertMessages(messages []Message) []map[string]any {
	converted := make([]map[string]any, 0, len(messages))
	var pending []pendingCall

	for messageIndex, message := range messages {
		out := map[string]any{"role": message.Role}

		switch {
		case message.Role == "assistant" && len(message.ToolCalls) > 0:
			pending = pending[:0]
			calls := make([]map[string]any, 0, len(message.ToolCalls))
			for callIndex, call := range message.ToolCalls {
				id := call.ID
				if id == "" {
					id = fmt.Sprintf("call_%d_%d", messageIndex, callIndex)
				}
				pending = append(pending, pendingCall{id: id, name: call.Function.Name})
				calls = append(calls, map[string]any{
					"id":   id,
					"type": "function",
					"function": map[string]any{
						"name":      call.Function.Name,
						"arguments": argumentsString(call.Function.Arguments),
					},
				})
			}
			out["content"] = message.Content
			out["tool_calls"] = calls

		case message.Role == "tool":
			id := message.ToolCallID
			if id == "" {
				id, pending = takePending(pending, message.ToolName)
			}
			if id != "" {
				out["tool_call_id"] = id
			}
			out["content"] = message.Content

		default:
			out["content"] = messageContent(message.Content, message.Images)
		}

		converted = append(converted, out)
	}

	return converted
}

// takePending removes and returns the id of the earliest pending call named name,
// or of the earliest pending call when name is empty or matches none.
func takePending(pending []pendingCall, name string) (string, []pendingCall) {
	if len(pending) == 0 {
		return "", pending
	}

	index := 0
	for i, call := range pending {
		if name != "" && call.name == name {
			index = i
			break
		}
	}

	id := pending[index].id
	return id, append(pending[:index], pending[index+1:]...)
}

// argumentsString renders Ollama's arguments object as the JSON string OpenAI expects.
func argumentsString(arguments json.RawMessage) string {
	trimmed := strings.TrimSpace(string(arguments))
	if trimmed == "" || trimmed == "null" {
		return "{}"
	}

	// Some clients already send a JSON-encoded string; unwrap it rather than double-encode.
	var asString string
	if err := json.Unmarshal(arguments, &asString); err == nil {
		return asString
	}

	return trimmed
}

// messageContent returns plain text, or OpenAI content parts when images are attached.
func messageContent(text string, images []string) any {
	if len(images) == 0 {
		return text
	}

	parts := make([]map[string]any, 0, len(images)+1)
	parts = append(parts, map[string]any{"type": "text", "text": text})
	for _, image := range images {
		parts = append(parts, map[string]any{
			"type":      "image_url",
			"image_url": map[string]any{"url": "data:" + imageMediaType(image) + ";base64," + image},
		})
	}

	return parts
}

// imageMediaType sniffs the media type from the base64 prefix of the image's magic
// bytes. Ollama sends bare base64 with no type, and data URLs require one.
func imageMediaType(base64Image string) string {
	switch {
	case strings.HasPrefix(base64Image, "iVBOR"):
		return "image/png"
	case strings.HasPrefix(base64Image, "R0lGOD"):
		return "image/gif"
	case strings.HasPrefix(base64Image, "UklGR"):
		return "image/webp"
	default:
		return "image/jpeg"
	}
}
