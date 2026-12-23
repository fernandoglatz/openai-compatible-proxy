package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
)

func newHeartbeatTestWriter() (*heartbeatWriter, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(rec)
	return &heartbeatWriter{ResponseWriter: ginCtx.Writer}, rec
}

func TestHeartbeatWriterPingOpensSSEStream(t *testing.T) {
	w, rec := newHeartbeatTestWriter()

	if !w.ping() {
		t.Fatalf("ping() = false, want true before any body write")
	}

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q, want text/event-stream", ct)
	}
	if !strings.HasPrefix(rec.Body.String(), ":") || !strings.HasSuffix(rec.Body.String(), "\n\n") {
		t.Errorf("body = %q, want an SSE comment line", rec.Body.String())
	}
}

func TestHeartbeatWriterStopsOnceBodyStarts(t *testing.T) {
	w, rec := newHeartbeatTestWriter()
	w.ping()
	before := rec.Body.Len()

	w.Write([]byte("data: {}\n\n"))

	if w.ping() {
		t.Errorf("ping() = true after body started, want false")
	}
	// Nothing beyond the handler's own bytes may reach the client.
	if got := rec.Body.String()[before:]; got != "data: {}\n\n" {
		t.Errorf("bytes after first write = %q, want only the handler payload", got)
	}
}

// A heartbeat commits 200 before the handler knows the upstream status. The real status
// can no longer go on the wire, but finishReasonWriter.done() relies on Status() to
// release the slot immediately on errors, so the intended status must survive.
func TestHeartbeatWriterReportsIntendedStatusAfterCommit(t *testing.T) {
	w, rec := newHeartbeatTestWriter()
	w.ping()

	w.WriteHeader(http.StatusInternalServerError)

	if rec.Code != http.StatusOK {
		t.Errorf("wire status = %d, want 200 (already committed)", rec.Code)
	}
	if w.Status() != http.StatusInternalServerError {
		t.Errorf("Status() = %d, want 500", w.Status())
	}
}

func TestHeartbeatWriterTransparentWithoutPing(t *testing.T) {
	w, rec := newHeartbeatTestWriter()

	w.WriteHeader(http.StatusUnauthorized)
	w.Write([]byte(`{"error":"nope"}`))

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401 passed through untouched", rec.Code)
	}
	if rec.Body.String() != `{"error":"nope"}` {
		t.Errorf("body = %q, want untouched", rec.Body.String())
	}
}

// The heartbeat runs on its own goroutine while the handler writes on another; a torn
// SSE frame would corrupt the stream for the client.
func TestHeartbeatWriterConcurrentPingAndWriteDoNotInterleave(t *testing.T) {
	w, rec := newHeartbeatTestWriter()
	var wg sync.WaitGroup

	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			w.ping()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			w.Write([]byte("data: {}\n\n"))
		}
	}()
	wg.Wait()

	for _, frame := range strings.SplitAfter(rec.Body.String(), "\n\n") {
		if frame == "" {
			continue
		}
		if !strings.HasPrefix(frame, ":") && frame != "data: {}\n\n" {
			t.Fatalf("torn frame in stream: %q", frame)
		}
	}
}

// lastSSEData returns the JSON payload of the last "data:" line in an SSE body.
func lastSSEData(t *testing.T, body string) map[string]any {
	t.Helper()
	var payload string
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "data: ") {
			payload = strings.TrimPrefix(line, "data: ")
		}
	}
	if payload == "" {
		t.Fatalf("no data line in SSE body %q", body)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
		t.Fatalf("data line %q is not JSON: %v", payload, err)
	}
	return decoded
}

// After a heartbeat commits 200, an upstream error body written verbatim is not an
// SSE event: clients discard it and show an empty answer. It must be re-emitted as an
// OpenAI streaming error chunk, which the OpenAI SDKs surface as an error.
func TestHeartbeatWriterReemitsErrorAsSSEAfterCommit(t *testing.T) {
	w, rec := newHeartbeatTestWriter()
	w.ping()

	w.WriteHeader(http.StatusBadRequest)
	w.Write([]byte(`{"error":{"message":"No models loaded.","type":"invalid_request_error"}}`))
	w.finish("/v1/chat/completions")

	body := rec.Body.String()
	if !strings.HasPrefix(body, heartbeatComment) {
		t.Errorf("body lost its heartbeat prefix: %q", body)
	}
	if !strings.HasSuffix(body, "\n\n") {
		t.Errorf("error event is not terminated as an SSE frame: %q", body)
	}
	errObj, _ := lastSSEData(t, body)["error"].(map[string]any)
	if errObj["message"] != "No models loaded." {
		t.Errorf("error = %v, want the upstream message", errObj)
	}
	if errObj["type"] != "invalid_request_error" {
		t.Errorf("error type = %v, want the upstream type kept", errObj["type"])
	}
}

// The proxy's own failure (e.g. the host never woke up) has a string error; it must be
// normalized to the object shape SDKs parse.
func TestHeartbeatWriterNormalizesStringErrorAfterCommit(t *testing.T) {
	w, rec := newHeartbeatTestWriter()
	w.ping()

	w.WriteHeader(http.StatusBadGateway)
	w.WriteString(`{"error":"failed to forward request to LM Studio"}`)
	w.finish("/v1/chat/completions")

	errObj, _ := lastSSEData(t, rec.Body.String())["error"].(map[string]any)
	if errObj["message"] != "failed to forward request to LM Studio" {
		t.Errorf("error = %v, want the proxy message", errObj)
	}
	if errObj["code"] != float64(http.StatusBadGateway) {
		t.Errorf("error code = %v, want the intended status", errObj["code"])
	}
}

func TestHeartbeatWriterReemitsAnthropicErrorEventOnMessages(t *testing.T) {
	w, rec := newHeartbeatTestWriter()
	w.ping()

	w.WriteHeader(http.StatusBadRequest)
	w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"bad model"}}`))
	w.finish("/v1/messages")

	body := rec.Body.String()
	if !strings.Contains(body, "event: error\n") {
		t.Errorf("Anthropic clients need an \"event: error\" frame: %q", body)
	}
	data := lastSSEData(t, body)
	errObj, _ := data["error"].(map[string]any)
	if data["type"] != "error" || errObj["message"] != "bad model" {
		t.Errorf("data = %v, want an Anthropic error event", data)
	}
}

// Without a heartbeat the real status is still on the wire, so the body must pass
// through untouched.
func TestHeartbeatWriterLeavesErrorUntouchedWithoutCommit(t *testing.T) {
	w, rec := newHeartbeatTestWriter()

	w.WriteHeader(http.StatusBadRequest)
	w.Write([]byte(`{"error":"x"}`))
	w.finish("/v1/chat/completions")

	if rec.Code != http.StatusBadRequest || rec.Body.String() != `{"error":"x"}` {
		t.Errorf("got %d %q, want the raw 400", rec.Code, rec.Body.String())
	}
}

func TestHeartbeatWriterLeavesSuccessfulStreamUntouched(t *testing.T) {
	w, rec := newHeartbeatTestWriter()
	w.ping()

	w.WriteHeader(http.StatusOK)
	w.Write([]byte("data: {\"choices\":[]}\n\n"))
	w.finish("/v1/chat/completions")

	if want := heartbeatComment + "data: {\"choices\":[]}\n\n"; rec.Body.String() != want {
		t.Errorf("body = %q, want %q", rec.Body.String(), want)
	}
}
