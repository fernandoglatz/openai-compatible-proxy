package response

// AnthropicErrorResponse represents the error envelope returned by the Anthropic
// Messages API, e.g. {"type":"error","error":{"type":"authentication_error",...}}.
type AnthropicErrorResponse struct {
	Type  string         `json:"type"`
	Error AnthropicError `json:"error"`
}

// AnthropicError represents the error detail in the Anthropic format
type AnthropicError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}
