package controller

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"fernandoglatz/openai-compatible-proxy/internal/core/common/utils/exceptions"

	"github.com/gin-gonic/gin"
)

// upstreamStub answers DoUpstreamRequest with a canned response and records the call.
type upstreamStub struct {
	status int
	body   string
	err    error

	calls   int
	gotPath string
	gotBody string
}

func (stub *upstreamStub) FetchAndSaveModels(ctx context.Context) *exceptions.WrappedError {
	return nil
}

func (stub *upstreamStub) ProxyRequestStreaming(ctx context.Context, ginCtx *gin.Context, method string, path string, requestBody []byte, headers http.Header) error {
	return nil
}

func (stub *upstreamStub) DoUpstreamRequest(ctx context.Context, method string, path string, body []byte) (*http.Response, error) {
	stub.calls++
	stub.gotPath = path
	stub.gotBody = string(body)
	if stub.err != nil {
		return nil, stub.err
	}
	return &http.Response{
		StatusCode: stub.status,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(stub.body)),
	}, nil
}

func ollamaEngine(stub *upstreamStub) *gin.Engine {
	gin.SetMode(gin.TestMode)
	controller := NewOllamaController(nil, stub)
	engine := gin.New()
	engine.Use(TraceMiddleware())
	engine.POST("/api/chat", controller.Chat)
	engine.POST("/api/generate", controller.Generate)
	return engine
}

func postJSON(engine *gin.Engine, path string, body string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	return recorder
}

// ndjsonLines decodes every line of an NDJSON body.
func ndjsonLines(t *testing.T, body string) []map[string]any {
	t.Helper()
	var lines []map[string]any
	scanner := bufio.NewScanner(strings.NewReader(body))
	for scanner.Scan() {
		if strings.TrimSpace(scanner.Text()) == "" {
			t.Errorf("blank line in NDJSON body: Ollama clients fail to unmarshal it")
			continue
		}
		var line map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			t.Fatalf("invalid NDJSON line %q: %v", scanner.Text(), err)
		}
		lines = append(lines, line)
	}
	return lines
}

const helloStream = "data: {\"choices\":[{\"delta\":{\"content\":\"Hel\"}}]}\n\n" +
	"data: {\"choices\":[{\"delta\":{\"content\":\"lo\"},\"finish_reason\":\"stop\"}]}\n\n" +
	"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2}}\n\n" +
	"data: [DONE]\n\n"

func TestOllamaChatStreamsNDJSON(t *testing.T) {
	stub := &upstreamStub{status: http.StatusOK, body: helloStream}
	recorder := postJSON(ollamaEngine(stub), "/api/chat", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", recorder.Code, recorder.Body.String())
	}
	if ct := recorder.Header().Get("Content-Type"); ct != "application/x-ndjson" {
		t.Errorf("Content-Type = %q, want application/x-ndjson", ct)
	}
	if stub.gotPath != "/v1/chat/completions" {
		t.Errorf("upstream path = %q", stub.gotPath)
	}

	lines := ndjsonLines(t, recorder.Body.String())
	if len(lines) != 3 {
		t.Fatalf("got %d lines, want 2 deltas + final: %s", len(lines), recorder.Body.String())
	}
	if content := lines[0]["message"].(map[string]any)["content"]; content != "Hel" {
		t.Errorf("first delta content = %v", content)
	}
	final := lines[2]
	if final["done"] != true || final["done_reason"] != "stop" || final["eval_count"] != float64(2) {
		t.Errorf("final line = %v", final)
	}
}

func TestOllamaChatNonStreamingReturnsOneJSONObject(t *testing.T) {
	stub := &upstreamStub{status: http.StatusOK, body: helloStream}
	recorder := postJSON(ollamaEngine(stub), "/api/chat", `{"model":"m","stream":false,"messages":[{"role":"user","content":"hi"}]}`)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", recorder.Code, recorder.Body.String())
	}
	if ct := recorder.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}

	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not one JSON object: %v\n%s", err, recorder.Body.String())
	}
	if body["done"] != true || body["message"].(map[string]any)["content"] != "Hello" {
		t.Errorf("body = %v, want the aggregated message", body)
	}
}

// Ollama clients show the "error" field of a failed call: the status and message
// from LM Studio must reach them in that shape.
func TestOllamaChatRelaysUpstreamErrorInOllamaShape(t *testing.T) {
	stub := &upstreamStub{status: http.StatusNotFound, body: `{"error":{"message":"model 'x' not found"}}`}
	recorder := postJSON(ollamaEngine(stub), "/api/chat", `{"model":"x","messages":[]}`)

	if recorder.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", recorder.Code)
	}
	var body map[string]any
	json.Unmarshal(recorder.Body.Bytes(), &body)
	if body["error"] != "model 'x' not found" {
		t.Errorf("body = %s, want {\"error\":\"model 'x' not found\"}", recorder.Body.String())
	}
}

func TestOllamaChatUnreachableUpstreamIsBadGateway(t *testing.T) {
	stub := &upstreamStub{err: errors.New("connection refused")}
	recorder := postJSON(ollamaEngine(stub), "/api/chat", `{"model":"m","messages":[]}`)

	if recorder.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", recorder.Code)
	}
	if !strings.Contains(recorder.Body.String(), `"error"`) {
		t.Errorf("body = %s, want an Ollama error object", recorder.Body.String())
	}
}

func TestOllamaChatRejectsBadRequestsWithoutCallingUpstream(t *testing.T) {
	for name, body := range map[string]string{
		"invalid json":  `{"model":`,
		"missing model": `{"messages":[{"role":"user","content":"hi"}]}`,
		"bad format":    `{"model":"m","messages":[],"format":"yaml"}`,
	} {
		t.Run(name, func(t *testing.T) {
			stub := &upstreamStub{status: http.StatusOK, body: helloStream}
			recorder := postJSON(ollamaEngine(stub), "/api/chat", body)

			if recorder.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", recorder.Code)
			}
			if !strings.Contains(recorder.Body.String(), `"error"`) {
				t.Errorf("body = %s, want an Ollama error object", recorder.Body.String())
			}
			if stub.calls != 0 {
				t.Errorf("upstream called %d times for a bad request", stub.calls)
			}
		})
	}
}

// Once streaming has begun the status is committed, so an in-band upstream failure
// must arrive as a final {"error":...} line rather than a silently truncated stream.
func TestOllamaChatStreamReportsInBandErrorAsLastLine(t *testing.T) {
	stream := "data: {\"choices\":[{\"delta\":{\"content\":\"par\"}}]}\n\n" +
		"data: {\"error\":{\"message\":\"Model unloaded\"}}\n\n"
	stub := &upstreamStub{status: http.StatusOK, body: stream}
	recorder := postJSON(ollamaEngine(stub), "/api/chat", `{"model":"m","messages":[]}`)

	lines := ndjsonLines(t, recorder.Body.String())
	last := lines[len(lines)-1]
	if last["error"] != "Model unloaded" {
		t.Errorf("last line = %v, want the upstream error", last)
	}
}

func TestOllamaGenerateStreamsResponseField(t *testing.T) {
	stub := &upstreamStub{status: http.StatusOK, body: helloStream}
	recorder := postJSON(ollamaEngine(stub), "/api/generate", `{"model":"m","prompt":"hi"}`)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", recorder.Code, recorder.Body.String())
	}
	lines := ndjsonLines(t, recorder.Body.String())
	if len(lines) != 3 || lines[0]["response"] != "Hel" || lines[2]["done"] != true {
		t.Errorf("lines = %v", lines)
	}
	if stub.gotPath != "/v1/chat/completions" {
		t.Errorf("upstream path = %q", stub.gotPath)
	}
}

func TestOllamaGenerateRawUsesCompletions(t *testing.T) {
	stream := "data: {\"choices\":[{\"text\":\"ok\",\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	stub := &upstreamStub{status: http.StatusOK, body: stream}
	recorder := postJSON(ollamaEngine(stub), "/api/generate", `{"model":"m","prompt":"hi","raw":true,"stream":false}`)

	if stub.gotPath != "/v1/completions" {
		t.Errorf("upstream path = %q, want /v1/completions", stub.gotPath)
	}
	var body map[string]any
	json.Unmarshal(recorder.Body.Bytes(), &body)
	if body["response"] != "ok" {
		t.Errorf("body = %s", recorder.Body.String())
	}
}

// An empty prompt is Ollama's "load the model" call: answer it without generating.
func TestOllamaGenerateEmptyPromptLoadsWithoutUpstream(t *testing.T) {
	stub := &upstreamStub{status: http.StatusOK, body: helloStream}
	recorder := postJSON(ollamaEngine(stub), "/api/generate", `{"model":"m"}`)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	if stub.calls != 0 {
		t.Errorf("upstream called %d times for a load-only request", stub.calls)
	}
	lines := ndjsonLines(t, recorder.Body.String())
	if len(lines) != 1 || lines[0]["done_reason"] != "load" {
		t.Errorf("lines = %v, want one load response", lines)
	}
}

func TestOllamaGenerateRejectsMissingModel(t *testing.T) {
	stub := &upstreamStub{status: http.StatusOK, body: helloStream}
	recorder := postJSON(ollamaEngine(stub), "/api/generate", `{"prompt":"hi"}`)

	if recorder.Code != http.StatusBadRequest || stub.calls != 0 {
		t.Errorf("status = %d, upstream calls = %d; want 400 and none", recorder.Code, stub.calls)
	}
}

func (stub *upstreamStub) DoUpstreamRequestNoWake(ctx context.Context, method string, path string, body []byte) (*http.Response, error) {
	return nil, errors.New("not used")
}

func (stub *upstreamStub) WakeHost(ctx context.Context) error {
	return errors.New("not used")
}
