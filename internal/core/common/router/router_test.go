package router

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fernandoglatz/openai-compatible-proxy/internal/core/common/utils"
	"fernandoglatz/openai-compatible-proxy/internal/core/entity"
	"fernandoglatz/openai-compatible-proxy/internal/infrastructure/config"
	"fernandoglatz/openai-compatible-proxy/internal/infrastructure/repository"

	"github.com/gin-gonic/gin"
)

// setupWithUpstream runs the real Setup against a fake LM Studio that answers every
// request with one complete chat/completions stream.
func setupWithUpstream(t *testing.T) (*gin.Engine, *[]string) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	var upstreamPaths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamPaths = append(upstreamPaths, r.URL.Path)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	t.Cleanup(upstream.Close)
	withDatabase(t)

	config.ApplicationConfig.Server.ContextPath = "/"
	config.ApplicationConfig.OpenAI.APIKeys = []string{"proxy-token"}
	config.ApplicationConfig.LMStudio.URL = upstream.URL
	config.ApplicationConfig.LMStudio.Timeout = 5 * time.Second
	config.ApplicationConfig.LMStudio.WOL.Enabled = false
	config.ApplicationConfig.LMStudio.ExactModelIDs = false
	config.ApplicationConfig.Scheduler = config.SchedulerConfig{
		Enabled:     true,
		IdleTimeout: 10 * time.Millisecond,
		GatedPaths:  []string{"/v1/messages", "/api/chat", "/api/generate"},
	}

	engine := gin.New()
	Setup(context.Background(), engine)
	return engine, &upstreamPaths
}

func serve(engine *gin.Engine, path string, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, req)
	return recorder
}

// /api/chat and /api/generate drive generation on the LM Studio host, so unlike the
// read-only Ollama routes they must not be open to anyone who can reach the proxy.
func TestOllamaGenerationRoutesRequireAuthentication(t *testing.T) {
	engine, upstreamPaths := setupWithUpstream(t)

	for _, path := range []string{"/api/chat", "/api/generate"} {
		recorder := serve(engine, path, `{"model":"m","prompt":"hi","messages":[]}`, nil)
		if recorder.Code != http.StatusUnauthorized {
			t.Errorf("%s without a token: status %d, want 401", path, recorder.Code)
		}
	}
	if len(*upstreamPaths) != 0 {
		t.Errorf("unauthenticated requests reached LM Studio: %v", *upstreamPaths)
	}
}

func TestOllamaGenerationRoutesTranslateToLMStudio(t *testing.T) {
	engine, upstreamPaths := setupWithUpstream(t)
	auth := map[string]string{"Authorization": "Bearer proxy-token"}

	chat := serve(engine, "/api/chat", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, auth)
	if chat.Code != http.StatusOK || !strings.Contains(chat.Body.String(), `"done":true`) {
		t.Errorf("/api/chat: status %d body %s", chat.Code, chat.Body.String())
	}

	generate := serve(engine, "/api/generate", `{"model":"m","prompt":"hi","stream":false}`, auth)
	if generate.Code != http.StatusOK || !strings.Contains(generate.Body.String(), `"response":"hi"`) {
		t.Errorf("/api/generate: status %d body %s", generate.Code, generate.Body.String())
	}

	for _, path := range *upstreamPaths {
		if path != "/v1/chat/completions" {
			t.Errorf("upstream got %s, want /v1/chat/completions", path)
		}
	}
}

// Claude Code and the Anthropic SDK authenticate with x-api-key; the request must
// reach LM Studio's /v1/messages through the proxy.
func TestAnthropicMessagesAcceptsXAPIKey(t *testing.T) {
	engine, upstreamPaths := setupWithUpstream(t)

	recorder := serve(engine, "/v1/messages", `{"model":"m","max_tokens":8,"messages":[]}`,
		map[string]string{"x-api-key": "proxy-token", "anthropic-version": "2023-06-01"})

	if recorder.Code != http.StatusOK {
		t.Errorf("status %d, body %s", recorder.Code, recorder.Body.String())
	}
	if len(*upstreamPaths) != 1 || (*upstreamPaths)[0] != "/v1/messages" {
		t.Errorf("upstream paths = %v, want [/v1/messages]", *upstreamPaths)
	}
}

// withStoredModel opens a real SQLite store holding model, as the LM Studio sync
// would have left it, and points the global database handle at it.
func withStoredModel(t *testing.T, model entity.Model) {
	t.Helper()
	db := withDatabase(t)
	if wrapped := repository.NewModelRepositoryWithDB(db).Save(context.Background(), &model); wrapped != nil {
		t.Fatalf("save model: %v", wrapped.Error)
	}
}

// withDatabase opens an empty, migrated SQLite store as the global database handle,
// as main does before Setup runs.
func withDatabase(t *testing.T) *sql.DB {
	t.Helper()
	migrations, err := filepath.Abs("../../../../scripts/sqlite/migrations")
	if err != nil {
		t.Fatalf("migrations path: %v", err)
	}
	db, err := utils.OpenDatabase(context.Background(), filepath.Join(t.TempDir(), "test.db"), migrations)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	previous := utils.Database.Client
	utils.Database.Client = db
	t.Cleanup(func() {
		utils.Database.Client = previous
		db.Close()
	})
	return db
}

// The motivating case: opencode configured with the Hugging Face repo name. Every
// generation route must reach LM Studio with LM Studio's own id.
func TestGenerationRoutesResolveModelNames(t *testing.T) {
	var upstreamModels []string
	gin.SetMode(gin.TestMode)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		upstreamModels = append(upstreamModels, r.URL.Path+" "+body.Model)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	t.Cleanup(upstream.Close)

	withStoredModel(t, entity.Model{
		Name:        "qwen3.8-27b-uncensored-heretic-native-mtp-preserved-v1",
		Publisher:   "llmfan46",
		DisplayName: "Qwen3.8 27B Ultra Uncensored Heretic NVFP4",
		Type:        "llm",
	})

	config.ApplicationConfig.Server.ContextPath = "/"
	config.ApplicationConfig.OpenAI.APIKeys = []string{"proxy-token"}
	config.ApplicationConfig.LMStudio.URL = upstream.URL
	config.ApplicationConfig.LMStudio.Timeout = 5 * time.Second
	config.ApplicationConfig.LMStudio.WOL.Enabled = false
	config.ApplicationConfig.LMStudio.ExactModelIDs = false
	config.ApplicationConfig.Scheduler = config.SchedulerConfig{}

	engine := gin.New()
	Setup(context.Background(), engine)
	auth := map[string]string{"Authorization": "Bearer proxy-token"}
	requested := "Qwen3.8-27B-Uncensored-Heretic-Native-MTP-Preserved-v1-NVFP4-GGUF"

	serve(engine, "/v1/chat/completions", `{"model":"`+requested+`","stream":true,"messages":[]}`, auth)
	serve(engine, "/api/v1/chat", `{"model":"`+requested+`","input":"hi"}`, auth)
	serve(engine, "/api/chat", `{"model":"`+requested+`:latest","messages":[]}`, auth)

	want := []string{
		"/v1/chat/completions qwen3.8-27b-uncensored-heretic-native-mtp-preserved-v1",
		"/api/v1/chat qwen3.8-27b-uncensored-heretic-native-mtp-preserved-v1",
		"/v1/chat/completions qwen3.8-27b-uncensored-heretic-native-mtp-preserved-v1",
	}
	if strings.Join(upstreamModels, "\n") != strings.Join(want, "\n") {
		t.Errorf("upstream received:\n%s\nwant:\n%s", strings.Join(upstreamModels, "\n"), strings.Join(want, "\n"))
	}
}

// setupDashboard runs the real Setup with the given dashboard config and an upstream
// that is never reached by these tests.
func setupDashboard(t *testing.T, ui config.UIConfig) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	withDatabase(t)
	upstream := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(upstream.Close)

	config.ApplicationConfig.Server.ContextPath = "/"
	config.ApplicationConfig.OpenAI.APIKeys = []string{"proxy-token"}
	config.ApplicationConfig.LMStudio.URL = upstream.URL
	config.ApplicationConfig.LMStudio.Timeout = 5 * time.Second
	config.ApplicationConfig.LMStudio.WOL.Enabled = false
	config.ApplicationConfig.Scheduler = config.SchedulerConfig{Enabled: true, IdleTimeout: 10 * time.Millisecond, GatedPaths: []string{"/v1/chat/completions"}}
	config.ApplicationConfig.UI = ui
	t.Cleanup(func() { config.ApplicationConfig.UI = config.UIConfig{} })

	engine := gin.New()
	Setup(context.Background(), engine)
	return engine
}

func request(engine *gin.Engine, method string, path string, body string, cookie *http.Cookie, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if cookie != nil {
		req.AddCookie(cookie)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, req)
	return recorder
}

// Nobody configured the dashboard: it must not exist, page or API.
func TestDashboardAbsentWhenUnconfigured(t *testing.T) {
	engine := setupDashboard(t, config.UIConfig{})

	for _, path := range []string{"/ui", "/ui/", "/ui/app.js", "/ui/api/state", "/ui/api/session"} {
		if code := request(engine, http.MethodGet, path, "", nil, nil).Code; code != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", path, code)
		}
	}
}

func TestDashboardPasswordFlow(t *testing.T) {
	engine := setupDashboard(t, config.UIConfig{Password: "s3cret"})

	if recorder := request(engine, http.MethodGet, "/ui", "", nil, nil); recorder.Code != http.StatusMovedPermanently || recorder.Header().Get("Location") != "/ui/" {
		t.Errorf("GET /ui: %d to %q, want a redirect to /ui/", recorder.Code, recorder.Header().Get("Location"))
	}
	page := request(engine, http.MethodGet, "/ui/", "", nil, nil)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "<title>") || !strings.HasPrefix(page.Header().Get("Content-Type"), "text/html") {
		t.Errorf("GET /ui/: %d %q", page.Code, page.Header().Get("Content-Type"))
	}
	if script := request(engine, http.MethodGet, "/ui/app.js", "", nil, nil); script.Code != http.StatusOK || !strings.Contains(script.Header().Get("Content-Type"), "javascript") {
		t.Errorf("GET /ui/app.js: %d %q", script.Code, script.Header().Get("Content-Type"))
	}

	if code := request(engine, http.MethodGet, "/ui/api/state", "", nil, nil).Code; code != http.StatusUnauthorized {
		t.Errorf("state before login: %d, want 401", code)
	}

	login := request(engine, http.MethodPost, "/ui/api/login", `{"password":"s3cret"}`, nil, nil)
	if login.Code != http.StatusOK {
		t.Fatalf("login: %d %s", login.Code, login.Body.String())
	}
	var cookie *http.Cookie
	for _, c := range login.Result().Cookies() {
		cookie = c
	}

	state := request(engine, http.MethodGet, "/ui/api/state", "", cookie, nil)
	if state.Code != http.StatusOK || !strings.Contains(state.Body.String(), `"queue":[]`) {
		t.Errorf("state after login: %d %s", state.Code, state.Body.String())
	}

	if code := request(engine, http.MethodPost, "/ui/api/pause", "", cookie, nil).Code; code != http.StatusForbidden {
		t.Errorf("pause without the action header: %d, want 403", code)
	}
	if code := request(engine, http.MethodPost, "/ui/api/pause", "", cookie, map[string]string{"X-Requested-With": "dashboard"}).Code; code != http.StatusOK {
		t.Errorf("pause: %d, want 200", code)
	}
	if body := request(engine, http.MethodGet, "/ui/api/state", "", cookie, nil).Body.String(); !strings.Contains(body, `"paused":true`) {
		t.Errorf("state after pause: %s", body)
	}
}

// A dashboard session is not an API credential.
func TestDashboardCookieDoesNotUnlockModelAPIs(t *testing.T) {
	engine := setupDashboard(t, config.UIConfig{Password: "s3cret"})
	login := request(engine, http.MethodPost, "/ui/api/login", `{"password":"s3cret"}`, nil, nil)
	cookie := login.Result().Cookies()[0]

	if code := request(engine, http.MethodPost, "/v1/chat/completions", `{"model":"m"}`, cookie, nil).Code; code != http.StatusUnauthorized {
		t.Errorf("model API with only a dashboard cookie: %d, want 401", code)
	}
}

func TestDashboardTrustedProxy(t *testing.T) {
	engine := setupDashboard(t, config.UIConfig{TrustedProxies: []string{"192.0.2.0/24"}})

	// httptest requests come from 192.0.2.1, inside the trusted range.
	recorder := request(engine, http.MethodGet, "/ui/api/state", "", nil, map[string]string{"X-Forwarded-User": "fernando"})
	if recorder.Code != http.StatusOK {
		t.Errorf("state via trusted proxy: %d, want 200", recorder.Code)
	}
}
