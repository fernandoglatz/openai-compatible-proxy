package controller

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"fernandoglatz/openai-compatible-proxy/internal/infrastructure/config"

	"github.com/gin-gonic/gin"
)

const (
	dashboardCookie        = "ocp_dashboard"
	dashboardSessionTTL    = 7 * 24 * time.Hour
	dashboardActionHeader  = "X-Requested-With"
	dashboardActionValue   = "dashboard"
	defaultForwardedHeader = "X-Forwarded-User"
	dashboardUserKey       = "dashboardUser"
	dashboardMethodKey     = "dashboardAuthMethod"

	loginMaxFailures   = 5
	loginFailureWindow = time.Minute
	loginLockout       = time.Minute
)

// UIAuth guards the session dashboard. A request is authorized when its TCP peer is a
// trusted proxy that names the user in the forwarded-user header, or when it carries
// a valid password session cookie. Sessions live in memory and end on restart.
type UIAuth struct {
	password        string
	cookiePath      string
	trustedNetworks []*net.IPNet
	userHeader      string
	now             func() time.Time

	mu          sync.Mutex
	sessions    map[string]time.Time // token -> expiry
	failures    []time.Time
	lockedUntil time.Time
}

// NewUIAuth builds the dashboard guard; it fails on a trusted proxy that is neither an
// IP nor a CIDR.
func NewUIAuth(cfg config.UIConfig, now func() time.Time) (*UIAuth, error) {
	auth := &UIAuth{
		password:   cfg.Password,
		cookiePath: "/ui",
		userHeader: cfg.ForwardedUserHeader,
		now:        now,
		sessions:   map[string]time.Time{},
	}
	if auth.userHeader == "" {
		auth.userHeader = defaultForwardedHeader
	}

	for _, entry := range cfg.TrustedProxies {
		network, err := parseNetwork(strings.TrimSpace(entry))
		if err != nil {
			return nil, fmt.Errorf("invalid ui.trusted-proxies entry %q: %w", entry, err)
		}
		auth.trustedNetworks = append(auth.trustedNetworks, network)
	}

	return auth, nil
}

func parseNetwork(entry string) (*net.IPNet, error) {
	if strings.Contains(entry, "/") {
		_, network, err := net.ParseCIDR(entry)
		return network, err
	}
	ip := net.ParseIP(entry)
	if ip == nil {
		return nil, fmt.Errorf("not an IP or CIDR")
	}
	bits := 128
	if ip.To4() != nil {
		ip, bits = ip.To4(), 32
	}
	return &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)}, nil
}

// SetCookiePath scopes the session cookie to the dashboard's path, which moves with
// server.context-path.
func (auth *UIAuth) SetCookiePath(path string) {
	auth.cookiePath = path
}

// Enabled reports whether any way to log in is configured.
func (auth *UIAuth) Enabled() bool {
	return auth.password != "" || len(auth.trustedNetworks) > 0
}

// User returns the authenticated user of a request that passed Middleware.
func (auth *UIAuth) User(ginCtx *gin.Context) string {
	return ginCtx.GetString(dashboardUserKey)
}

// Middleware answers 404 while the dashboard is disabled and 401 to unauthenticated
// callers; otherwise it records the user for the handlers.
func (auth *UIAuth) Middleware() gin.HandlerFunc {
	return func(ginCtx *gin.Context) {
		if !auth.Enabled() {
			ginCtx.AbortWithStatus(http.StatusNotFound)
			return
		}

		user, method := auth.authenticate(ginCtx)
		if user == "" {
			ginCtx.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "login required", "password_login": auth.password != ""})
			return
		}

		ginCtx.Set(dashboardUserKey, user)
		ginCtx.Set(dashboardMethodKey, method)
		ginCtx.Next()
	}
}

// RequireActionHeader rejects state-changing calls without the dashboard's custom
// header: a cross-site form or image cannot set it, and a cross-site script that
// tries is stopped by the CORS preflight.
func (auth *UIAuth) RequireActionHeader() gin.HandlerFunc {
	return func(ginCtx *gin.Context) {
		if ginCtx.GetHeader(dashboardActionHeader) != dashboardActionValue {
			ginCtx.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "missing " + dashboardActionHeader + " header"})
			return
		}
		ginCtx.Next()
	}
}

// Session reports whether the caller is logged in, and how.
func (auth *UIAuth) Session(ginCtx *gin.Context) {
	if !auth.Enabled() {
		ginCtx.AbortWithStatus(http.StatusNotFound)
		return
	}
	user, method := auth.authenticate(ginCtx)
	ginCtx.JSON(http.StatusOK, gin.H{
		"authenticated":  user != "",
		"user":           user,
		"method":         method,
		"password_login": auth.password != "",
	})
}

// Login checks the configured password and opens a session.
func (auth *UIAuth) Login(ginCtx *gin.Context) {
	if !auth.Enabled() || auth.password == "" {
		ginCtx.AbortWithStatus(http.StatusNotFound)
		return
	}

	var body struct {
		Password string `json:"password"`
	}
	if err := ginCtx.ShouldBindJSON(&body); err != nil {
		ginCtx.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}

	auth.mu.Lock()
	now := auth.now()
	if now.Before(auth.lockedUntil) {
		auth.mu.Unlock()
		ginCtx.JSON(http.StatusTooManyRequests, gin.H{"error": "too many failed logins, try again in a minute"})
		return
	}
	if subtle.ConstantTimeCompare([]byte(body.Password), []byte(auth.password)) != 1 {
		auth.recordFailureLocked(now)
		auth.mu.Unlock()
		ginCtx.JSON(http.StatusUnauthorized, gin.H{"error": "wrong password"})
		return
	}
	auth.failures = nil
	token, err := newSessionToken()
	if err != nil {
		auth.mu.Unlock()
		ginCtx.JSON(http.StatusInternalServerError, gin.H{"error": "could not create a session"})
		return
	}
	auth.sessions[token] = now.Add(dashboardSessionTTL)
	auth.mu.Unlock()

	http.SetCookie(ginCtx.Writer, &http.Cookie{
		Name:     dashboardCookie,
		Value:    token,
		Path:     auth.cookiePath,
		MaxAge:   int(dashboardSessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   isHTTPS(ginCtx.Request),
		SameSite: http.SameSiteStrictMode,
	})
	ginCtx.JSON(http.StatusOK, gin.H{"authenticated": true, "method": "password"})
}

// Logout ends the caller's password session.
func (auth *UIAuth) Logout(ginCtx *gin.Context) {
	if cookie, err := ginCtx.Request.Cookie(dashboardCookie); err == nil {
		auth.mu.Lock()
		delete(auth.sessions, cookie.Value)
		auth.mu.Unlock()
	}
	http.SetCookie(ginCtx.Writer, &http.Cookie{
		Name: dashboardCookie, Value: "", Path: auth.cookiePath, MaxAge: -1,
		HttpOnly: true, Secure: isHTTPS(ginCtx.Request), SameSite: http.SameSiteStrictMode,
	})
	ginCtx.JSON(http.StatusOK, gin.H{"authenticated": false})
}

// authenticate returns the user and the method ("proxy" or "password"), or "" when
// the request carries no valid credential.
func (auth *UIAuth) authenticate(ginCtx *gin.Context) (string, string) {
	if auth.fromTrustedProxy(ginCtx.Request) {
		if user := strings.TrimSpace(ginCtx.GetHeader(auth.userHeader)); user != "" {
			return user, "proxy"
		}
	}

	cookie, err := ginCtx.Request.Cookie(dashboardCookie)
	if err != nil || auth.password == "" {
		return "", ""
	}

	auth.mu.Lock()
	defer auth.mu.Unlock()
	expiry, ok := auth.sessions[cookie.Value]
	if !ok {
		return "", ""
	}
	if !auth.now().Before(expiry) {
		delete(auth.sessions, cookie.Value)
		return "", ""
	}
	return "admin", "password"
}

// fromTrustedProxy checks the TCP peer, never X-Forwarded-For, which any client sets.
func (auth *UIAuth) fromTrustedProxy(request *http.Request) bool {
	host, _, err := net.SplitHostPort(request.RemoteAddr)
	if err != nil {
		host = request.RemoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, network := range auth.trustedNetworks {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// recordFailureLocked counts a failed login and starts a lockout after
// loginMaxFailures failures within loginFailureWindow.
func (auth *UIAuth) recordFailureLocked(now time.Time) {
	recent := auth.failures[:0]
	for _, failure := range auth.failures {
		if now.Sub(failure) < loginFailureWindow {
			recent = append(recent, failure)
		}
	}
	auth.failures = append(recent, now)

	if len(auth.failures) >= loginMaxFailures {
		auth.lockedUntil = now.Add(loginLockout)
		auth.failures = nil
	}
}

func newSessionToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// isHTTPS reports whether the browser reached us over HTTPS, directly or through a
// TLS-terminating proxy. A spoofed header only makes the cookie stricter.
func isHTTPS(request *http.Request) bool {
	return request.TLS != nil || strings.EqualFold(request.Header.Get("X-Forwarded-Proto"), "https")
}
