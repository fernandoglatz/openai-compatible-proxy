package controller

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"fernandoglatz/openai-compatible-proxy/internal/core/common/utils/exceptions"
	"fernandoglatz/openai-compatible-proxy/internal/core/scheduler"

	"github.com/gin-gonic/gin"
)

// streamThenFail writes a partial upstream response, then fails like a cut stream.
type streamThenFail struct {
	contentType string
	partial     string
}

func (stub *streamThenFail) FetchAndSaveModels(ctx context.Context) *exceptions.WrappedError {
	return nil
}

func (stub *streamThenFail) ProxyRequestStreaming(ctx context.Context, ginCtx *gin.Context, method string, path string, requestBody []byte, headers http.Header) error {
	if stub.partial == "" {
		return errors.New("dial tcp: connection refused")
	}
	ginCtx.Header("Content-Type", stub.contentType)
	ginCtx.Status(http.StatusOK)
	ginCtx.Writer.WriteString(stub.partial)
	return context.Canceled
}

func (stub *streamThenFail) DoUpstreamRequest(ctx context.Context, method string, path string, body []byte) (*http.Response, error) {
	return nil, errors.New("not used")
}

func (stub *streamThenFail) DoUpstreamRequestNoWake(ctx context.Context, method string, path string, body []byte) (*http.Response, error) {
	return nil, errors.New("not used")
}

func (stub *streamThenFail) WakeHost(ctx context.Context) error {
	return errors.New("not used")
}

func proxyWith(stub *streamThenFail, cause error, path string) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	controller := NewLMStudioProxyController(stub)
	engine := gin.New()
	engine.POST(path, func(ginCtx *gin.Context) {
		if cause != nil {
			ctx, cancel := context.WithCancelCause(ginCtx.Request.Context())
			cancel(cause)
			ginCtx.Request = ginCtx.Request.WithContext(ctx)
		}
		controller.ProxyRequest(ginCtx)
	})
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`)))
	return recorder
}

// Stopping a generation mid-stream must tell the client why, as an SSE event it
// parses, instead of appending a raw JSON line every SSE client discards.
func TestProxyReportsDashboardStopAsSSEErrorEvent(t *testing.T) {
	stub := &streamThenFail{contentType: "text/event-stream", partial: "data: {\"choices\":[{\"delta\":{\"content\":\"tok\"}}]}\n\n"}
	recorder := proxyWith(stub, scheduler.ErrStopped, "/v1/chat/completions")

	body := recorder.Body.String()
	if !strings.HasSuffix(body, "\n\n") || !strings.Contains(body, `data: {"error":{"message":"generation stopped from the dashboard"`) {
		t.Errorf("body = %q, want a final SSE error event naming the dashboard stop", body)
	}
	if strings.Contains(body, `{"error":"failed to forward`) {
		t.Errorf("body = %q still carries the raw JSON error", body)
	}
}

func TestProxyReportsAnthropicStopAsErrorEvent(t *testing.T) {
	stub := &streamThenFail{contentType: "text/event-stream; charset=utf-8", partial: "event: content_block_delta\ndata: {}\n\n"}
	body := proxyWith(stub, scheduler.ErrStopped, "/v1/messages").Body.String()

	if !strings.Contains(body, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"generation stopped from the dashboard\"}}") {
		t.Errorf("body = %q, want an Anthropic error event", body)
	}
}

// A stream cut for another reason still gets a readable event, not raw JSON.
func TestProxyReportsUpstreamCutAsSSEErrorEvent(t *testing.T) {
	stub := &streamThenFail{contentType: "text/event-stream", partial: "data: {}\n\n"}
	body := proxyWith(stub, nil, "/v1/chat/completions").Body.String()

	if !strings.Contains(body, `data: {"error":{"message":"`) || strings.Contains(body, `{"error":"failed to forward`) {
		t.Errorf("body = %q, want an SSE error event", body)
	}
}

// A committed non-SSE body (a JSON completion) must not get anything appended: it
// would turn valid JSON into garbage.
func TestProxyAppendsNothingToCommittedJSON(t *testing.T) {
	stub := &streamThenFail{contentType: "application/json", partial: `{"choices":[]`}
	if body := proxyWith(stub, scheduler.ErrStopped, "/v1/chat/completions").Body.String(); body != `{"choices":[]` {
		t.Errorf("body = %q, want the partial body untouched", body)
	}
}

// Nothing written yet: the client still gets a real 502.
func TestProxyAnswers502WhenUpstreamFailsBeforeResponding(t *testing.T) {
	recorder := proxyWith(&streamThenFail{}, nil, "/v1/chat/completions")
	if recorder.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", recorder.Code)
	}
}
