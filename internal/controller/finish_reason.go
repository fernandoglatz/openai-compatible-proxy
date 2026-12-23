package controller

import (
	"bytes"
	"regexp"
)

// finishReasonRe matches a quoted finish_reason value in either an SSE chunk
// stream or a single JSON body. A null value has no quotes and is not matched.
var finishReasonRe = regexp.MustCompile(`"finish_reason"\s*:\s*"([^"]+)"`)

// lastFinishReason returns the last quoted finish_reason value in buf, or "".
func lastFinishReason(buf []byte) string {
	matches := finishReasonRe.FindAllSubmatch(buf, -1)
	if len(matches) == 0 {
		return ""
	}
	return string(matches[len(matches)-1][1])
}

// isSessionDone reports whether a finish_reason means the session's turn is
// complete. "tool_calls", unknown values, and "" are treated as not done, so the
// scheduler holds the slot for the grace window in those cases.
func isSessionDone(finishReason string) bool {
	switch finishReason {
	case "stop", "length", "content_filter":
		return true
	default:
		return false
	}
}

// responseEventRe matches the OpenAI Responses API streaming terminal event,
// e.g. {"type":"response.completed"}. responseStatusRe matches the non-streamed
// terminal status, e.g. {"status":"completed"}. The Responses API never emits
// finish_reason, so these are its "turn is done" signals.
var responseEventRe = regexp.MustCompile(`"type"\s*:\s*"response\.(completed|failed|incomplete)"`)
var responseStatusRe = regexp.MustCompile(`"status"\s*:\s*"(completed|failed|incomplete)"`)

// isResponsesDone reports whether buf contains a Responses-API terminal signal.
func isResponsesDone(buf []byte) bool {
	return responseEventRe.Match(buf) || responseStatusRe.Match(buf)
}

// stopReasonRe matches a quoted stop_reason in the Anthropic Messages API, both in a
// streamed message_delta event and a single JSON body. message_start carries a null
// stop_reason, which has no quotes and is not matched.
var stopReasonRe = regexp.MustCompile(`"stop_reason"\s*:\s*"([^"]+)"`)

// isAnthropicDone reports whether the last stop_reason in buf ends the turn.
// "tool_use" (the client must run a tool and continue) and "pause_turn" (the turn is
// to be resumed) hold the slot, as do unknown values.
func isAnthropicDone(buf []byte) bool {
	matches := stopReasonRe.FindAllSubmatch(buf, -1)
	if len(matches) == 0 {
		return false
	}

	switch string(matches[len(matches)-1][1]) {
	case "end_turn", "max_tokens", "stop_sequence", "refusal":
		return true
	default:
		return false
	}
}

// nativeChatEndRe matches the terminal event of LM Studio's streamed /api/v1/chat;
// nativeChatStatsRe matches the final stats block a non-streamed body carries. The
// endpoint runs its tools server-side and reports no finish reason, so a complete
// response always means a finished turn.
var nativeChatEndRe = regexp.MustCompile(`"type"\s*:\s*"chat\.end"`)
var nativeChatStatsRe = regexp.MustCompile(`"total_output_tokens"\s*:`)

// isNativeChatDone reports whether buf holds a complete /api/v1/chat response.
func isNativeChatDone(buf []byte) bool {
	return nativeChatEndRe.Match(buf) || nativeChatStatsRe.Match(buf)
}

var ollamaDoneRe = regexp.MustCompile(`"done"\s*:\s*true`)
var ollamaToolCallsRe = regexp.MustCompile(`"tool_calls"\s*:`)

// isOllamaDone reports whether the last NDJSON object in buf is the final
// "done":true chunk of an Ollama /api/chat or /api/generate response. A final chunk
// that hands tool calls to the client holds the slot, as "tool_calls" does on
// chat/completions: the agent continues once its tool has run.
func isOllamaDone(buf []byte) bool {
	last := lastNonEmptyLine(buf)
	return ollamaDoneRe.Match(last) && !ollamaToolCallsRe.Match(last)
}

func lastNonEmptyLine(buf []byte) []byte {
	lines := bytes.Split(bytes.TrimSpace(buf), []byte("\n"))
	return lines[len(lines)-1]
}
