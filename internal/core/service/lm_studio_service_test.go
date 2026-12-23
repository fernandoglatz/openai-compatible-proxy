package service

import (
	"context"
	"fernandoglatz/openai-compatible-proxy/internal/core/model/dto"
	"fernandoglatz/openai-compatible-proxy/internal/infrastructure/api"
	"fernandoglatz/openai-compatible-proxy/internal/infrastructure/config"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// proxyAndCaptureUpstreamAuth proxies a request carrying clientAuthorization and
// returns the Authorization header LM Studio actually received.
func proxyAndCaptureUpstreamAuth(t *testing.T, lmStudioAPIKey string, clientAuthorization string) string {
	t.Helper()
	gin.SetMode(gin.TestMode)

	upstreamAuthorization := ""
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		upstreamAuthorization = req.Header.Get("Authorization")
		writer.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	config.ApplicationConfig.LMStudio.URL = upstream.URL
	config.ApplicationConfig.LMStudio.APIKey = lmStudioAPIKey

	service := NewLMStudioService(api.NewLMStudioAPI(), nil)

	recorder := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(recorder)
	ginCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	headers := http.Header{}
	headers.Set("Authorization", clientAuthorization)
	headers.Set("X-Custom-Header", "should-be-forwarded")

	err := service.ProxyRequestStreaming(ginCtx.Request.Context(), ginCtx, http.MethodPost, "/v1/chat/completions", []byte("{}"), headers)
	if err != nil {
		t.Fatalf("ProxyRequestStreaming returned error: %v", err)
	}

	return upstreamAuthorization
}

// TestProxyPreservesQueryString guards GET /api/v1/models/download/status, which
// identifies its job by query parameter: dropping the query string silently breaks it.
func TestProxyPreservesQueryString(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var upstreamRawQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		upstreamRawQuery = req.URL.RawQuery
		writer.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	config.ApplicationConfig.LMStudio.URL = upstream.URL
	config.ApplicationConfig.LMStudio.APIKey = ""

	service := NewLMStudioService(api.NewLMStudioAPI(), nil)

	recorder := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(recorder)
	ginCtx.Request = httptest.NewRequest(http.MethodGet, "/api/v1/models/download/status?jobId=abc%2Fdef&other=1", nil)

	err := service.ProxyRequestStreaming(ginCtx.Request.Context(), ginCtx, http.MethodGet, "/api/v1/models/download/status", nil, http.Header{})
	if err != nil {
		t.Fatalf("ProxyRequestStreaming returned error: %v", err)
	}

	if want := "jobId=abc%2Fdef&other=1"; upstreamRawQuery != want {
		t.Errorf("upstream got RawQuery %q, want %q", upstreamRawQuery, want)
	}
}

// TestProxyOmitsQueryStringWhenAbsent ensures no stray "?" is appended when the
// incoming request carries no query string.
func TestProxyOmitsQueryStringWhenAbsent(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var upstreamRequestURI string
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		upstreamRequestURI = req.RequestURI
		writer.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	config.ApplicationConfig.LMStudio.URL = upstream.URL
	config.ApplicationConfig.LMStudio.APIKey = ""

	service := NewLMStudioService(api.NewLMStudioAPI(), nil)

	recorder := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(recorder)
	ginCtx.Request = httptest.NewRequest(http.MethodGet, "/api/v1/models", nil)

	err := service.ProxyRequestStreaming(ginCtx.Request.Context(), ginCtx, http.MethodGet, "/api/v1/models", nil, http.Header{})
	if err != nil {
		t.Fatalf("ProxyRequestStreaming returned error: %v", err)
	}

	if want := "/api/v1/models"; upstreamRequestURI != want {
		t.Errorf("upstream got RequestURI %q, want %q (no trailing '?')", upstreamRequestURI, want)
	}
}

func TestProxyReplacesClientTokenWithLMStudioKey(t *testing.T) {
	upstreamAuthorization := proxyAndCaptureUpstreamAuth(t, "lm-studio-key", "Bearer client-proxy-token")

	if want := "Bearer lm-studio-key"; upstreamAuthorization != want {
		t.Errorf("upstream got Authorization %q, want %q", upstreamAuthorization, want)
	}
}

func TestProxyDropsClientTokenWhenNoLMStudioKeyConfigured(t *testing.T) {
	upstreamAuthorization := proxyAndCaptureUpstreamAuth(t, "", "Bearer client-proxy-token")

	if upstreamAuthorization != "" {
		t.Errorf("upstream got Authorization %q, want it dropped entirely", upstreamAuthorization)
	}
}

func TestConvertToInternalModelCarriesV1Metadata(t *testing.T) {
	service := NewLMStudioService(nil, nil)

	model := service.convertToInternalModel(dto.LMStudioModel{
		ID:                "google/gemma-4",
		Object:            "model",
		Type:              "llm",
		Publisher:         "google",
		Arch:              "gemma",
		CompatibilityType: "gguf",
		Quantization:      "Q4_K_M",
		State:             "loaded",
		MaxContextLength:  8192,
		DisplayName:       "Gemma 4",
		SizeBytes:         16000000000,
		ParamsString:      "26B-A4B",
		Capabilities:      []string{"completion", "chat", "tools"},
		LoadedInstanceIDs: []string{"inst-1"},
	})

	if model.Name != "google/gemma-4" {
		t.Errorf("Name = %q, want the DTO ID", model.Name)
	}
	if model.DisplayName != "Gemma 4" {
		t.Errorf("DisplayName = %q, want \"Gemma 4\"", model.DisplayName)
	}
	if model.SizeBytes != 16000000000 {
		t.Errorf("SizeBytes = %d, want 16000000000", model.SizeBytes)
	}
	if model.ParamsString != "26B-A4B" {
		t.Errorf("ParamsString = %q, want \"26B-A4B\"", model.ParamsString)
	}
	if !reflect.DeepEqual(model.Capabilities, []string{"completion", "chat", "tools"}) {
		t.Errorf("Capabilities = %v, want [completion chat tools]", model.Capabilities)
	}
	if !reflect.DeepEqual(model.LoadedInstanceIDs, []string{"inst-1"}) {
		t.Errorf("LoadedInstanceIDs = %v, want [inst-1]", model.LoadedInstanceIDs)
	}
}

// The v0 sync path supplies none of the v1 metadata; it must degrade to zero values
// rather than failing, since consumers fall back on emptiness.
func TestConvertToInternalModelV0PathLeavesV1MetadataEmpty(t *testing.T) {
	service := NewLMStudioService(nil, nil)

	model := service.convertToInternalModel(dto.LMStudioModel{ID: "m", Type: "llm", State: "loaded"})

	if model.DisplayName != "" || model.SizeBytes != 0 || model.ParamsString != "" {
		t.Errorf("v1 metadata is non-zero on the v0 path: %+v", model)
	}
	if len(model.Capabilities) != 0 || len(model.LoadedInstanceIDs) != 0 {
		t.Errorf("v1 slices are non-empty on the v0 path: %+v", model)
	}
}

// Anthropic clients send the proxy token as x-api-key. Forwarding it would hand a
// proxy credential to LM Studio, and LM Studio (which accepts x-api-key on
// /v1/messages) could reject the request for carrying a key it does not know.
func TestProxyDropsClientXAPIKey(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var upstreamAPIKey, upstreamAuthorization, upstreamVersion string
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		upstreamAPIKey = req.Header.Get("X-Api-Key")
		upstreamAuthorization = req.Header.Get("Authorization")
		upstreamVersion = req.Header.Get("Anthropic-Version")
		writer.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	config.ApplicationConfig.LMStudio.URL = upstream.URL
	config.ApplicationConfig.LMStudio.APIKey = "lm-studio-key"

	service := NewLMStudioService(api.NewLMStudioAPI(), nil)

	recorder := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(recorder)
	ginCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	headers := http.Header{}
	headers.Set("x-api-key", "client-proxy-token")
	headers.Set("anthropic-version", "2023-06-01")

	err := service.ProxyRequestStreaming(ginCtx.Request.Context(), ginCtx, http.MethodPost, "/v1/messages", []byte("{}"), headers)
	if err != nil {
		t.Fatalf("ProxyRequestStreaming returned error: %v", err)
	}

	if upstreamAPIKey != "" {
		t.Errorf("upstream got x-api-key %q, want it dropped", upstreamAPIKey)
	}
	if want := "Bearer lm-studio-key"; upstreamAuthorization != want {
		t.Errorf("upstream got Authorization %q, want %q", upstreamAuthorization, want)
	}
	if upstreamVersion != "2023-06-01" {
		t.Errorf("upstream got anthropic-version %q, want it forwarded", upstreamVersion)
	}
}

// The Ollama translation sends its own body upstream and reads the response itself,
// so it needs a raw call that still carries LM Studio's key.
func TestDoUpstreamRequestSendsBodyWithLMStudioAuth(t *testing.T) {
	var gotMethod, gotPath, gotAuthorization, gotContentType, gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		gotMethod, gotPath = req.Method, req.URL.Path
		gotAuthorization = req.Header.Get("Authorization")
		gotContentType = req.Header.Get("Content-Type")
		body, _ := io.ReadAll(req.Body)
		gotBody = string(body)
		writer.WriteHeader(http.StatusTeapot)
		writer.Write([]byte("upstream says hi"))
	}))
	defer upstream.Close()

	config.ApplicationConfig.LMStudio.URL = upstream.URL
	config.ApplicationConfig.LMStudio.APIKey = "lm-studio-key"

	service := NewLMStudioService(api.NewLMStudioAPI(), nil)
	resp, err := service.DoUpstreamRequest(context.Background(), http.MethodPost, "/v1/chat/completions", []byte(`{"model":"m"}`))
	if err != nil {
		t.Fatalf("DoUpstreamRequest: %v", err)
	}
	defer resp.Body.Close()

	if gotMethod != http.MethodPost || gotPath != "/v1/chat/completions" {
		t.Errorf("upstream got %s %s", gotMethod, gotPath)
	}
	if gotAuthorization != "Bearer lm-studio-key" {
		t.Errorf("upstream got Authorization %q", gotAuthorization)
	}
	if gotContentType != "application/json" {
		t.Errorf("upstream got Content-Type %q", gotContentType)
	}
	if gotBody != `{"model":"m"}` {
		t.Errorf("upstream got body %q", gotBody)
	}

	// The response is handed back untouched, error statuses included.
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusTeapot || string(body) != "upstream says hi" {
		t.Errorf("got %d %q, want the upstream response as-is", resp.StatusCode, body)
	}
}

func TestDoUpstreamRequestReturnsConnectionError(t *testing.T) {
	upstream := httptest.NewServer(http.NotFoundHandler())
	config.ApplicationConfig.LMStudio.URL = upstream.URL
	config.ApplicationConfig.LMStudio.WOL.Enabled = false
	upstream.Close()

	service := NewLMStudioService(api.NewLMStudioAPI(), nil)
	if resp, err := service.DoUpstreamRequest(context.Background(), http.MethodPost, "/v1/chat/completions", nil); err == nil {
		resp.Body.Close()
		t.Error("DoUpstreamRequest returned no error with nothing listening")
	}
}

// wolListener stands in for the LAN broadcast address: WakeOnLAN sends its magic
// packet here, so a test can tell whether one was sent.
func wolListener(t *testing.T) (*net.UDPConn, string) {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn, conn.LocalAddr().String()
}

func packetArrives(conn *net.UDPConn, within time.Duration) bool {
	conn.SetReadDeadline(time.Now().Add(within))
	buf := make([]byte, 256)
	_, _, err := conn.ReadFromUDP(buf)
	return err == nil
}

// configureAsleepHost points LM Studio at a closed port with WoL enabled, as when the
// gaming PC is asleep.
func configureAsleepHost(t *testing.T, broadcast string) {
	t.Helper()
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	config.ApplicationConfig.LMStudio.URL = closed.URL
	config.ApplicationConfig.LMStudio.WOL.Enabled = true
	config.ApplicationConfig.LMStudio.WOL.MacAddress = "3c:7c:3f:00:00:01"
	config.ApplicationConfig.LMStudio.WOL.BroadcastAddress = broadcast
	config.ApplicationConfig.LMStudio.WOL.MaxRetries = 1
	config.ApplicationConfig.LMStudio.WOL.RetryWait = time.Millisecond
	t.Cleanup(func() { config.ApplicationConfig.LMStudio.WOL.Enabled = false })
}

// Loading or unloading a model from the dashboard must never wake a sleeping host.
func TestDoUpstreamRequestNoWakeNeverSendsWakeOnLAN(t *testing.T) {
	conn, broadcast := wolListener(t)
	configureAsleepHost(t, broadcast)
	service := NewLMStudioService(api.NewLMStudioAPI(), nil)

	resp, err := service.DoUpstreamRequestNoWake(context.Background(), http.MethodPost, "/api/v1/models/load", []byte(`{}`))
	if err == nil {
		resp.Body.Close()
		t.Fatal("DoUpstreamRequestNoWake succeeded against a closed port")
	}
	if packetArrives(conn, 200*time.Millisecond) {
		t.Error("a Wake-on-LAN packet was sent")
	}

	// Control: the waking variant does send one, so the listener really works.
	if resp, err := service.DoUpstreamRequest(context.Background(), http.MethodPost, "/v1/chat/completions", []byte(`{}`)); err == nil {
		resp.Body.Close()
	}
	if !packetArrives(conn, time.Second) {
		t.Error("control: DoUpstreamRequest sent no Wake-on-LAN packet")
	}
}

func TestDoUpstreamRequestNoWakeSendsAuthenticatedRequest(t *testing.T) {
	var gotAuth, gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
	}))
	defer upstream.Close()
	config.ApplicationConfig.LMStudio.URL = upstream.URL
	config.ApplicationConfig.LMStudio.APIKey = "lm-key"

	service := NewLMStudioService(api.NewLMStudioAPI(), nil)
	resp, err := service.DoUpstreamRequestNoWake(context.Background(), http.MethodPost, "/api/v1/models/unload", []byte(`{"instance_id":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if gotAuth != "Bearer lm-key" || gotBody != `{"instance_id":"x"}` {
		t.Errorf("upstream got auth %q body %q", gotAuth, gotBody)
	}
}

func TestWakeHostSendsMagicPacket(t *testing.T) {
	conn, broadcast := wolListener(t)
	configureAsleepHost(t, broadcast)
	service := NewLMStudioService(api.NewLMStudioAPI(), nil)

	if err := service.WakeHost(context.Background()); err != nil {
		t.Fatalf("WakeHost: %v", err)
	}
	if !packetArrives(conn, time.Second) {
		t.Error("WakeHost sent no magic packet")
	}
}

func TestWakeHostFailsWhenWakeOnLANDisabled(t *testing.T) {
	config.ApplicationConfig.LMStudio.WOL.Enabled = false
	service := NewLMStudioService(api.NewLMStudioAPI(), nil)
	if err := service.WakeHost(context.Background()); err == nil {
		t.Error("WakeHost succeeded with Wake-on-LAN disabled")
	}
}
