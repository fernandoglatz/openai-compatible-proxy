package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"

	"fernandoglatz/openai-compatible-proxy/internal/core/common/utils/log"
	"fernandoglatz/openai-compatible-proxy/internal/core/model/response"
	"fernandoglatz/openai-compatible-proxy/internal/core/scheduler"
	"fernandoglatz/openai-compatible-proxy/internal/infrastructure/config"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const sessionIDHeader = "X-Session-Id"

// sessionKeyOf identifies the caller's session. opencode sends X-Session-Id on
// every request (one id per session, and each subagent is its own session). Without
// the header, fall back to the client IP so unkeyed callers still map to a key.
func sessionKeyOf(ginCtx *gin.Context) string {
	if id := ginCtx.Request.Header.Get(sessionIDHeader); id != "" {
		return "sid:" + id
	}
	return "ip:" + ginCtx.ClientIP()
}

// isStreamingRequest reports whether the caller asked for a streamed (SSE) response.
// Only those may be heartbeated: an SSE comment is ignored by every compliant parser,
// whereas injecting bytes into a single JSON body would corrupt it. The body is
// restored, so the proxy controllers downstream still forward it verbatim.
func isStreamingRequest(ginCtx *gin.Context) bool {
	return readRequestMeta(ginCtx).Stream
}

// isGatedPath reports whether path should pass through the scheduler. Matching is by
// suffix, so one entry (e.g. "/v1/chat/completions") covers both the OpenAI (/v1/...)
// and LM Studio native (/api/v1/...) namespaces.
func isGatedPath(path string, gated []string) bool {
	for _, g := range gated {
		if strings.HasSuffix(path, g) {
			return true
		}
	}
	return false
}

// ndjsonPaths are the gated endpoints that stream newline-delimited JSON instead of
// SSE (the Ollama emulation). Their clients unmarshal every line, so an SSE comment
// heartbeat would break the stream: these are never heartbeated.
var ndjsonPaths = []string{"/api/chat", "/api/generate"}

func isNDJSONPath(path string) bool {
	for _, p := range ndjsonPaths {
		if strings.HasSuffix(path, p) {
			return true
		}
	}
	return false
}

// SchedulerMiddleware serializes gated generation requests through sched and, when
// sessions is set, records each turn for the dashboard. Every gated request runs on
// its own cancellable context, which is how the dashboard stops a generation. When
// the scheduler is disabled or the path is not gated, it forwards unchanged.
func SchedulerMiddleware(sched *scheduler.Scheduler, sessions *scheduler.SessionTracker, cfg config.SchedulerConfig) gin.HandlerFunc {
	return func(ginCtx *gin.Context) {
		if !cfg.Enabled || !isGatedPath(ginCtx.Request.URL.Path, cfg.GatedPaths) {
			ginCtx.Next()
			return
		}

		ctx := GetContext(ginCtx)
		key := sessionKeyOf(ginCtx)
		path := ginCtx.Request.URL.Path
		meta := readRequestMeta(ginCtx)

		// Start before Acquire: the silence that trips intermediaries begins the moment
		// the request queues, and continues until the upstream's first byte.
		if cfg.HeartbeatInterval > 0 && !isNDJSONPath(path) && meta.Stream {
			// A heartbeat commits the response headers before the upstream's are known,
			// so the upstream's Content-Encoding would be dropped while its compressed
			// body is still forwarded verbatim - the client would read gzip as text.
			// Asking upstream for identity encoding keeps the committed headers honest;
			// SSE deltas are small and the hop in front of this service can still
			// compress on its own.
			ginCtx.Request.Header.Del("Accept-Encoding")

			heartbeat := &heartbeatWriter{ResponseWriter: ginCtx.Writer}
			ginCtx.Writer = heartbeat
			stopHeartbeat := startHeartbeat(ginCtx.Request.Context(), heartbeat, cfg.HeartbeatAfter, cfg.HeartbeatInterval)
			// Deferred, so it runs after the handler and the slot release: stop the pings,
			// then deliver an error the committed 200 would otherwise have swallowed.
			defer func() {
				stopHeartbeat()
				heartbeat.finish(path)
			}()
		}

		clientCtx := ginCtx.Request.Context()
		requestCtx, cancel := context.WithCancelCause(clientCtx)
		defer cancel(nil)

		var stoppedByOperator atomic.Bool
		request := scheduler.Request{
			ID:      uuid.NewString(),
			Key:     key,
			Model:   meta.Model,
			Path:    path,
			Client:  truncatePreview(ginCtx.Request.UserAgent()),
			Preview: meta.Preview,
			Cancel: func() {
				stoppedByOperator.Store(true)
				cancel(scheduler.ErrStopped)
			},
		}
		finished := func(outcome scheduler.Outcome) {
			if sessions != nil {
				sessions.Finished(key, outcome)
			}
		}
		if sessions != nil {
			sessions.Seen(request)
		}

		release, err := sched.AcquireRequest(requestCtx, request)
		if errors.Is(err, scheduler.ErrCancelled) {
			log.Info(ctx).Msg(fmt.Sprintf("Request of %s dropped from the dashboard", key))
			finished(scheduler.OutcomeCancelled)
			ginCtx.AbortWithStatusJSON(http.StatusServiceUnavailable, droppedRequestBody(path))
			return
		}
		if err != nil {
			log.Info(ctx).Msg(fmt.Sprintf("Scheduler wait canceled for %s: %v", key, err))
			finished(scheduler.OutcomeClientLeft)
			ginCtx.Abort()
			return
		}

		// The slot can be granted at the same instant the client disconnects: Acquire
		// selects between "granted" and "canceled" and resolves randomly when both are
		// ready, so success here does not mean anyone is still listening. Running the
		// handler would burn a full generation on a departed client while the next
		// session waits, so hand the slot straight back instead.
		if err := clientCtx.Err(); err != nil {
			log.Info(ctx).Msg(fmt.Sprintf("Scheduler slot granted to departed client %s: %v", key, err))
			release(true)
			finished(scheduler.OutcomeClientLeft)
			ginCtx.Abort()
			return
		}

		ginCtx.Request = ginCtx.Request.WithContext(requestCtx)
		writer := &finishReasonWriter{ResponseWriter: ginCtx.Writer}
		ginCtx.Writer = writer
		defer func() {
			done := writer.done()
			release(done || stoppedByOperator.Load())
			finished(turnOutcome(stoppedByOperator.Load(), clientCtx.Err() != nil, writer.Status(), done))
		}()

		ginCtx.Next()
	}
}

// turnOutcome classifies how a turn ended, for the dashboard.
func turnOutcome(stoppedByOperator bool, clientLeft bool, status int, done bool) scheduler.Outcome {
	switch {
	case stoppedByOperator:
		return scheduler.OutcomeCancelled
	case clientLeft:
		return scheduler.OutcomeClientLeft
	case status >= http.StatusBadRequest:
		return scheduler.OutcomeError
	case done:
		return scheduler.OutcomeCompleted
	default:
		return scheduler.OutcomeToolCall
	}
}

// droppedRequestBody is the error answered to a request dropped while waiting, in the
// shape the client of path parses: Anthropic on /v1/messages, Ollama's {"error": "..."}
// on the NDJSON routes, OpenAI otherwise.
func droppedRequestBody(path string) any {
	message := scheduler.ErrCancelled.Error()
	switch {
	case isAnthropicMessagesPath(path):
		return response.AnthropicErrorResponse{Type: "error", Error: response.AnthropicError{Type: "api_error", Message: message}}
	case isNDJSONPath(path):
		return gin.H{"error": message}
	default:
		return response.OpenAIErrorResponse{Error: response.OpenAIError{Message: message, Type: "server_error", Code: "cancelled"}}
	}
}
