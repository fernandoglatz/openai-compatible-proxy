package controller

import (
	"bytes"
	"encoding/json"
	"strconv"
)

// upstreamError is the message and type read from an error body, whichever API
// family produced it.
type upstreamError struct {
	Message string
	Type    string
}

// parseErrorBody reads an error body shaped {"error":{"message","type"}} (OpenAI and
// Anthropic, which adds a top-level "type"), {"error":"..."} (this proxy, LM Studio
// on some paths) or plain text.
func parseErrorBody(body []byte, status int) upstreamError {
	trimmed := bytes.TrimSpace(body)

	var envelope struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(trimmed, &envelope); err == nil && len(envelope.Error) > 0 {
		var text string
		if err := json.Unmarshal(envelope.Error, &text); err == nil {
			return upstreamError{Message: text}
		}

		var object struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		}
		if err := json.Unmarshal(envelope.Error, &object); err == nil && object.Message != "" {
			return upstreamError{Message: object.Message, Type: object.Type}
		}
	}

	if len(trimmed) > 0 {
		return upstreamError{Message: string(trimmed)}
	}
	return upstreamError{Message: "upstream request failed with status " + strconv.Itoa(status)}
}

// sseErrorEvent renders an error as the SSE frame the client of path expects:
// Anthropic's "event: error" on /v1/messages, and on every other streamed endpoint an
// OpenAI error chunk ({"error":{...}} on a data line), which the OpenAI-compatible
// SDKs turn into an error instead of dropping it.
func sseErrorEvent(path string, status int, body []byte) string {
	parsed := parseErrorBody(body, status)

	if isAnthropicMessagesPath(path) {
		errorType := parsed.Type
		if errorType == "" {
			errorType = "api_error"
		}
		type anthropicError struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		}
		payload, _ := json.Marshal(struct {
			Type  string         `json:"type"`
			Error anthropicError `json:"error"`
		}{"error", anthropicError{Type: errorType, Message: parsed.Message}})
		return "event: error\ndata: " + string(payload) + "\n\n"
	}

	errorType := parsed.Type
	if errorType == "" {
		errorType = "server_error"
	}
	type openAIError struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    int    `json:"code"`
	}
	payload, _ := json.Marshal(struct {
		Error openAIError `json:"error"`
	}{openAIError{Message: parsed.Message, Type: errorType, Code: status}})
	return "data: " + string(payload) + "\n\n"
}
