package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fernandoglatz/openai-compatible-proxy/internal/infrastructure/config"

	"github.com/gin-gonic/gin"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// authEngine wires UIAuth the way the router does: a protected state route, a
// protected action route that also needs the action header, and the login routes.
func authEngine(t *testing.T, cfg config.UIConfig, clock *fakeClock) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	auth, err := NewUIAuth(cfg, clock.now)
	if err != nil {
		t.Fatalf("NewUIAuth: %v", err)
	}

	engine := gin.New()
	ui := engine.Group("/ui/api")
	ui.POST("/login", auth.Login)
	ui.POST("/logout", auth.Logout)
	ui.GET("/session", auth.Session)
	protected := ui.Group("", auth.Middleware())
	protected.GET("/state", func(c *gin.Context) { c.String(http.StatusOK, "user="+auth.User(c)) })
	protected.POST("/pause", auth.RequireActionHeader(), func(c *gin.Context) { c.String(http.StatusOK, "paused") })
	return engine
}

type authRequest struct {
	method, path, body, peer string
	headers                  map[string]string
	cookie                   *http.Cookie
}

func doAuth(engine *gin.Engine, r authRequest) *httptest.ResponseRecorder {
	req := httptest.NewRequest(r.method, r.path, strings.NewReader(r.body))
	req.RemoteAddr = "203.0.113.9:5555"
	if r.peer != "" {
		req.RemoteAddr = r.peer
	}
	for key, value := range r.headers {
		req.Header.Set(key, value)
	}
	if r.cookie != nil {
		req.AddCookie(r.cookie)
	}
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, req)
	return recorder
}

func sessionCookieFrom(t *testing.T, recorder *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, cookie := range recorder.Result().Cookies() {
		if cookie.Name == dashboardCookie {
			return cookie
		}
	}
	t.Fatalf("no %s cookie in %v", dashboardCookie, recorder.Header()["Set-Cookie"])
	return nil
}

func login(t *testing.T, engine *gin.Engine, password string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"password": password})
	return doAuth(engine, authRequest{method: http.MethodPost, path: "/ui/api/login", body: string(body)})
}

var start2026 = time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

// With neither auth method configured the dashboard must not exist at all.
func TestUIAuthDisabledAnswers404(t *testing.T) {
	engine := authEngine(t, config.UIConfig{}, &fakeClock{t: start2026})

	for _, r := range []authRequest{
		{method: http.MethodGet, path: "/ui/api/state"},
		{method: http.MethodGet, path: "/ui/api/session"},
		{method: http.MethodPost, path: "/ui/api/login", body: `{"password":""}`},
	} {
		if code := doAuth(engine, r).Code; code != http.StatusNotFound {
			t.Errorf("%s %s: status %d, want 404", r.method, r.path, code)
		}
	}
}

func TestUIAuthTrustedProxyHeader(t *testing.T) {
	cfg := config.UIConfig{TrustedProxies: []string{"172.16.0.0/12", "127.0.0.1"}}
	engine := authEngine(t, cfg, &fakeClock{t: start2026})
	user := map[string]string{"X-Forwarded-User": "fernando@example.com"}

	tests := []struct {
		name    string
		peer    string
		headers map[string]string
		want    int
	}{
		{"trusted CIDR with header", "172.18.0.5:40000", user, http.StatusOK},
		{"trusted single IP with header", "127.0.0.1:40000", user, http.StatusOK},
		{"untrusted peer with header", "198.51.100.50:40000", user, http.StatusUnauthorized},
		{"untrusted peer spoofing X-Forwarded-For", "198.51.100.50:40000", map[string]string{"X-Forwarded-User": "x", "X-Forwarded-For": "172.18.0.5"}, http.StatusUnauthorized},
		{"trusted peer without header", "172.18.0.5:40000", nil, http.StatusUnauthorized},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := doAuth(engine, authRequest{method: http.MethodGet, path: "/ui/api/state", peer: test.peer, headers: test.headers})
			if recorder.Code != test.want {
				t.Errorf("status %d, want %d", recorder.Code, test.want)
			}
			if test.want == http.StatusOK && recorder.Body.String() != "user=fernando@example.com" {
				t.Errorf("body %q, want the forwarded user", recorder.Body.String())
			}
		})
	}
}

func TestUIAuthCustomForwardedUserHeader(t *testing.T) {
	cfg := config.UIConfig{TrustedProxies: []string{"10.0.0.1"}, ForwardedUserHeader: "Remote-User"}
	engine := authEngine(t, cfg, &fakeClock{t: start2026})

	recorder := doAuth(engine, authRequest{method: http.MethodGet, path: "/ui/api/state", peer: "10.0.0.1:1", headers: map[string]string{"Remote-User": "ana"}})
	if recorder.Code != http.StatusOK {
		t.Errorf("status %d, want 200 with the configured header", recorder.Code)
	}
}

func TestUIAuthPasswordLogin(t *testing.T) {
	engine := authEngine(t, config.UIConfig{Password: "correct horse"}, &fakeClock{t: start2026})

	if code := doAuth(engine, authRequest{method: http.MethodGet, path: "/ui/api/state"}).Code; code != http.StatusUnauthorized {
		t.Errorf("state without login: %d, want 401", code)
	}
	if code := login(t, engine, "wrong").Code; code != http.StatusUnauthorized {
		t.Errorf("wrong password: %d, want 401", code)
	}

	recorder := login(t, engine, "correct horse")
	if recorder.Code != http.StatusOK {
		t.Fatalf("right password: %d, want 200", recorder.Code)
	}
	cookie := sessionCookieFrom(t, recorder)
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.Path != "/ui" {
		t.Errorf("cookie = %+v, want HttpOnly, SameSite=Strict, Path=/ui", cookie)
	}
	if len(cookie.Value) < 43 {
		t.Errorf("session token %q is shorter than 32 random bytes", cookie.Value)
	}

	if code := doAuth(engine, authRequest{method: http.MethodGet, path: "/ui/api/state", cookie: cookie}).Code; code != http.StatusOK {
		t.Errorf("state with cookie: %d, want 200", code)
	}
	if code := doAuth(engine, authRequest{method: http.MethodGet, path: "/ui/api/state", cookie: &http.Cookie{Name: dashboardCookie, Value: "forged"}}).Code; code != http.StatusUnauthorized {
		t.Errorf("forged cookie: %d, want 401", code)
	}
}

func TestUIAuthCookieSecureOverHTTPS(t *testing.T) {
	engine := authEngine(t, config.UIConfig{Password: "pw"}, &fakeClock{t: start2026})
	body, _ := json.Marshal(map[string]string{"password": "pw"})
	recorder := doAuth(engine, authRequest{method: http.MethodPost, path: "/ui/api/login", body: string(body), headers: map[string]string{"X-Forwarded-Proto": "https"}})

	if cookie := sessionCookieFrom(t, recorder); !cookie.Secure {
		t.Error("cookie not Secure behind an HTTPS proxy")
	}
}

func TestUIAuthSessionExpiresAfterSevenDays(t *testing.T) {
	clock := &fakeClock{t: start2026}
	engine := authEngine(t, config.UIConfig{Password: "pw"}, clock)
	cookie := sessionCookieFrom(t, login(t, engine, "pw"))

	clock.advance(7*24*time.Hour - time.Minute)
	if code := doAuth(engine, authRequest{method: http.MethodGet, path: "/ui/api/state", cookie: cookie}).Code; code != http.StatusOK {
		t.Errorf("just before expiry: %d, want 200", code)
	}
	clock.advance(2 * time.Minute)
	if code := doAuth(engine, authRequest{method: http.MethodGet, path: "/ui/api/state", cookie: cookie}).Code; code != http.StatusUnauthorized {
		t.Errorf("after expiry: %d, want 401", code)
	}
}

func TestUIAuthLogoutInvalidatesSession(t *testing.T) {
	engine := authEngine(t, config.UIConfig{Password: "pw"}, &fakeClock{t: start2026})
	cookie := sessionCookieFrom(t, login(t, engine, "pw"))

	if code := doAuth(engine, authRequest{method: http.MethodPost, path: "/ui/api/logout", cookie: cookie}).Code; code != http.StatusOK {
		t.Fatalf("logout: %d", code)
	}
	if code := doAuth(engine, authRequest{method: http.MethodGet, path: "/ui/api/state", cookie: cookie}).Code; code != http.StatusUnauthorized {
		t.Errorf("state after logout: %d, want 401", code)
	}
}

func TestUIAuthLocksOutAfterFiveFailures(t *testing.T) {
	clock := &fakeClock{t: start2026}
	engine := authEngine(t, config.UIConfig{Password: "pw"}, clock)

	for i := 0; i < 5; i++ {
		if code := login(t, engine, "guess").Code; code != http.StatusUnauthorized {
			t.Fatalf("failure %d: %d, want 401", i+1, code)
		}
	}
	if code := login(t, engine, "pw").Code; code != http.StatusTooManyRequests {
		t.Errorf("right password during lockout: %d, want 429", code)
	}

	clock.advance(61 * time.Second)
	if code := login(t, engine, "pw").Code; code != http.StatusOK {
		t.Errorf("right password after lockout: %d, want 200", code)
	}
}

// Failures spread out over time never add up to a lockout.
func TestUIAuthFailuresOutsideWindowDoNotLockOut(t *testing.T) {
	clock := &fakeClock{t: start2026}
	engine := authEngine(t, config.UIConfig{Password: "pw"}, clock)

	for i := 0; i < 10; i++ {
		login(t, engine, "guess")
		clock.advance(20 * time.Second)
	}
	if code := login(t, engine, "pw").Code; code != http.StatusOK {
		t.Errorf("right password after slow failures: %d, want 200", code)
	}
}

func TestUIAuthActionsRequireHeader(t *testing.T) {
	engine := authEngine(t, config.UIConfig{Password: "pw"}, &fakeClock{t: start2026})
	cookie := sessionCookieFrom(t, login(t, engine, "pw"))

	if code := doAuth(engine, authRequest{method: http.MethodPost, path: "/ui/api/pause", cookie: cookie}).Code; code != http.StatusForbidden {
		t.Errorf("action without header: %d, want 403", code)
	}
	withHeader := map[string]string{"X-Requested-With": "dashboard"}
	if code := doAuth(engine, authRequest{method: http.MethodPost, path: "/ui/api/pause", cookie: cookie, headers: withHeader}).Code; code != http.StatusOK {
		t.Errorf("action with header: %d, want 200", code)
	}
}

func TestUIAuthSessionReportsState(t *testing.T) {
	engine := authEngine(t, config.UIConfig{Password: "pw"}, &fakeClock{t: start2026})

	var anonymous map[string]any
	json.Unmarshal(doAuth(engine, authRequest{method: http.MethodGet, path: "/ui/api/session"}).Body.Bytes(), &anonymous)
	if anonymous["authenticated"] != false || anonymous["password_login"] != true {
		t.Errorf("anonymous session = %v", anonymous)
	}

	cookie := sessionCookieFrom(t, login(t, engine, "pw"))
	var logged map[string]any
	json.Unmarshal(doAuth(engine, authRequest{method: http.MethodGet, path: "/ui/api/session", cookie: cookie}).Body.Bytes(), &logged)
	if logged["authenticated"] != true || logged["method"] != "password" {
		t.Errorf("logged-in session = %v", logged)
	}
}

func TestNewUIAuthRejectsInvalidTrustedProxy(t *testing.T) {
	if _, err := NewUIAuth(config.UIConfig{TrustedProxies: []string{"not-an-ip"}}, time.Now); err == nil {
		t.Error("NewUIAuth accepted an invalid trusted proxy")
	}
}
