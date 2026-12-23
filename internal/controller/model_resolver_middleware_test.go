package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"fernandoglatz/openai-compatible-proxy/internal/core/common/utils/exceptions"
	"fernandoglatz/openai-compatible-proxy/internal/core/entity"

	"github.com/gin-gonic/gin"
)

const lmStudioID = "qwen3.8-27b-uncensored-heretic-native-mtp-preserved-v1"

var resolverCatalog = []entity.Model{{
	Name:        lmStudioID,
	Publisher:   "llmfan46",
	DisplayName: "Qwen3.8 27B Ultra Uncensored Heretic NVFP4",
	Type:        "llm",
}}

// failingModelService stands in for a database that cannot be read.
type failingModelService struct{ stubModelService }

func (stub *failingModelService) GetAll(ctx context.Context) ([]entity.Model, *exceptions.WrappedError) {
	return nil, &exceptions.WrappedError{Message: "database is locked"}
}

// resolverRecorder runs the middleware in front of a handler that captures what it
// would forward upstream.
type resolverRecorder struct {
	body          string
	contentLength int64
	header        string
}

func runResolver(t *testing.T, models interface {
	GetAll(context.Context) ([]entity.Model, *exceptions.WrappedError)
}, enabled bool, method string, body string) resolverRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)

	var seen resolverRecorder
	engine := gin.New()
	engine.Use(TraceMiddleware())
	engine.Use(ModelResolverMiddleware(models, enabled))
	engine.Any("/v1/chat/completions", func(ginCtx *gin.Context) {
		raw, _ := io.ReadAll(ginCtx.Request.Body)
		seen = resolverRecorder{
			body:          string(raw),
			contentLength: ginCtx.Request.ContentLength,
			header:        ginCtx.Request.Header.Get("Content-Length"),
		}
	})

	req := httptest.NewRequest(method, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Length", strconv.Itoa(len(body)))
	engine.ServeHTTP(httptest.NewRecorder(), req)
	return seen
}

func TestModelResolverRewritesMismatchedModel(t *testing.T) {
	body := `{"model":"Qwen3.8-27B-Uncensored-Heretic-Native-MTP-Preserved-v1-NVFP4-GGUF","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	seen := runResolver(t, &stubModelService{models: resolverCatalog}, true, http.MethodPost, body)

	var forwarded map[string]any
	if err := json.Unmarshal([]byte(seen.body), &forwarded); err != nil {
		t.Fatalf("forwarded body is not JSON: %v (%q)", err, seen.body)
	}
	if forwarded["model"] != lmStudioID {
		t.Errorf("model = %v, want %q", forwarded["model"], lmStudioID)
	}
	if forwarded["stream"] != true {
		t.Errorf("stream = %v, want the other fields preserved", forwarded["stream"])
	}
	if messages, _ := forwarded["messages"].([]any); len(messages) != 1 {
		t.Errorf("messages = %v, want them preserved", forwarded["messages"])
	}
	if seen.contentLength != int64(len(seen.body)) {
		t.Errorf("ContentLength = %d, want %d for the rewritten body", seen.contentLength, len(seen.body))
	}
	if seen.header != "" && seen.header != strconv.Itoa(len(seen.body)) {
		t.Errorf("stale Content-Length header %q for a %d-byte body", seen.header, len(seen.body))
	}
}

// The common case must cost nothing and change nothing: an exact id is forwarded
// byte-for-byte, so key order, spacing and large image payloads are untouched.
func TestModelResolverLeavesExactModelByteIdentical(t *testing.T) {
	body := `{ "stream": true,   "model": "` + lmStudioID + `", "messages": [] }`
	seen := runResolver(t, &stubModelService{models: resolverCatalog}, true, http.MethodPost, body)

	if seen.body != body {
		t.Errorf("body = %q, want it untouched", seen.body)
	}
}

func TestModelResolverLeavesRequestsItCannotResolve(t *testing.T) {
	tests := []struct {
		name   string
		models interface {
			GetAll(context.Context) ([]entity.Model, *exceptions.WrappedError)
		}
		enabled bool
		method  string
		body    string
	}{
		{"unknown model", &stubModelService{models: resolverCatalog}, true, http.MethodPost, `{"model":"llama-3.1-8b"}`},
		{"no model field", &stubModelService{models: resolverCatalog}, true, http.MethodPost, `{"input":"hi"}`},
		{"model is not a string", &stubModelService{models: resolverCatalog}, true, http.MethodPost, `{"model":42}`},
		{"not JSON", &stubModelService{models: resolverCatalog}, true, http.MethodPost, `model=qwen3.8-27b`},
		{"JSON array", &stubModelService{models: resolverCatalog}, true, http.MethodPost, `[{"model":"qwen3.8-27b"}]`},
		{"empty body", &stubModelService{models: resolverCatalog}, true, http.MethodPost, ``},
		{"GET request", &stubModelService{models: resolverCatalog}, true, http.MethodGet, `{"model":"qwen3.8-27b"}`},
		{"database unreadable", &failingModelService{}, true, http.MethodPost, `{"model":"qwen3.8-27b"}`},
		{"empty catalog", &stubModelService{}, true, http.MethodPost, `{"model":"qwen3.8-27b"}`},
		{"disabled by config", &stubModelService{models: resolverCatalog}, false, http.MethodPost, `{"model":"qwen3.8-27b"}`},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			seen := runResolver(t, test.models, test.enabled, test.method, test.body)
			if seen.body != test.body {
				t.Errorf("body = %q, want it untouched", seen.body)
			}
		})
	}
}

// Prompts are full of code; re-encoding must not turn "<", ">" or "&" into \u003c
// escapes in fields the resolver never meant to touch.
func TestModelResolverKeepsOtherFieldsUnescaped(t *testing.T) {
	body := `{"model":"qwen3.8-27b","messages":[{"role":"user","content":"if a < b && b > c {}"}]}`
	seen := runResolver(t, &stubModelService{models: resolverCatalog}, true, http.MethodPost, body)

	if !strings.Contains(seen.body, `"if a < b && b > c {}"`) {
		t.Errorf("forwarded body %q re-escaped the prompt", seen.body)
	}
	if !strings.Contains(seen.body, `"model":"`+lmStudioID+`"`) {
		t.Errorf("forwarded body %q lacks the resolved model", seen.body)
	}
}

// A download names a model that is not installed yet, so it must never be rewritten
// to an installed one: a different quant of an installed repo normalizes to the
// installed id, and the rewrite would silently download nothing new.
func TestModelResolverSkipsModelDownload(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var forwarded string
	engine := gin.New()
	engine.Use(TraceMiddleware())
	engine.Use(ModelResolverMiddleware(&stubModelService{models: resolverCatalog}, true))
	engine.POST("/api/v1/models/download", func(ginCtx *gin.Context) {
		raw, _ := io.ReadAll(ginCtx.Request.Body)
		forwarded = string(raw)
	})

	body := `{"model":"llmfan46/Qwen3.8-27B-Uncensored-Heretic-Native-MTP-Preserved-v1-GGUF"}`
	engine.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/v1/models/download", strings.NewReader(body)))

	if forwarded != body {
		t.Errorf("download body = %q, want it untouched", forwarded)
	}
}
