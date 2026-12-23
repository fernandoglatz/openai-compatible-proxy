package controller

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"

	"github.com/gin-gonic/gin"
)

// previewRunes bounds the request preview the dashboard shows for a session.
const previewRunes = 100

// requestMeta is what the scheduler middleware reads from a gated request body: whether
// it streams, and the model and last user text the dashboard shows.
type requestMeta struct {
	Stream  bool
	Model   string
	Preview string
}

// readRequestMeta reads the JSON body once, restoring it for the handlers downstream.
// A body that is not a JSON object yields an empty requestMeta.
func readRequestMeta(ginCtx *gin.Context) requestMeta {
	if ginCtx.Request == nil || ginCtx.Request.Body == nil {
		return requestMeta{}
	}

	body, err := io.ReadAll(ginCtx.Request.Body)
	ginCtx.Request.Body.Close()
	ginCtx.Request.Body = io.NopCloser(bytes.NewReader(body))
	if err != nil {
		return requestMeta{}
	}

	var payload struct {
		Stream   json.RawMessage `json:"stream"`
		Model    json.RawMessage `json:"model"`
		Messages json.RawMessage `json:"messages"`
		Input    json.RawMessage `json:"input"`
		Prompt   json.RawMessage `json:"prompt"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return requestMeta{}
	}

	var meta requestMeta
	_ = json.Unmarshal(payload.Stream, &meta.Stream)
	_ = json.Unmarshal(payload.Model, &meta.Model)
	meta.Preview = truncatePreview(firstNonEmpty(
		lastUserMessageText(payload.Messages),
		inputText(payload.Input),
		promptText(payload.Prompt),
	))
	return meta
}

// lastUserMessageText reads the last "user" message of a chat, Anthropic or Ollama
// messages array, whose content is a string or a list of parts.
func lastUserMessageText(raw json.RawMessage) string {
	var messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &messages) != nil {
		return ""
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			if text := contentText(messages[i].Content); text != "" {
				return text
			}
		}
	}
	return ""
}

// inputText reads a Responses API or LM Studio native chat "input": a string, or a
// list of items whose last one with text wins.
func inputText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}

	var items []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
		Text    string          `json:"text"`
	}
	if json.Unmarshal(raw, &items) != nil {
		return ""
	}
	for i := len(items) - 1; i >= 0; i-- {
		if items[i].Role != "" && items[i].Role != "user" {
			continue
		}
		if text := firstNonEmpty(items[i].Text, contentText(items[i].Content)); text != "" {
			return text
		}
	}
	return ""
}

// promptText reads a completions "prompt": a string or a list of strings.
func promptText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var texts []string
	if json.Unmarshal(raw, &texts) == nil && len(texts) > 0 {
		return texts[0]
	}
	return ""
}

// contentText joins the text of a content value: a string, or parts carrying "text"
// (chat, Anthropic, Responses input_text).
func contentText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}

	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		if part.Text != "" {
			texts = append(texts, part.Text)
		}
	}
	return strings.Join(texts, " ")
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// truncatePreview collapses whitespace and cuts the text to previewRunes runes.
func truncatePreview(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	runes := []rune(text)
	if len(runes) <= previewRunes {
		return text
	}
	return string(runes[:previewRunes]) + "…"
}
