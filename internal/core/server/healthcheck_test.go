package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHealthURL(t *testing.T) {
	tests := []struct {
		name        string
		listening   string
		contextPath string
		want        string
	}{
		{"wildcard IPv4 host", "0.0.0.0:8082", "/", "http://127.0.0.1:8082/health"},
		{"empty host", ":8080", "/", "http://127.0.0.1:8080/health"},
		{"wildcard IPv6 host", "[::]:9000", "/", "http://127.0.0.1:9000/health"},
		{"specific host kept", "10.0.0.5:8080", "/", "http://10.0.0.5:8080/health"},
		{"specific IPv6 host kept", "[::1]:8080", "/", "http://[::1]:8080/health"},
		{"context path without trailing slash", "0.0.0.0:8080", "/proxy", "http://127.0.0.1:8080/proxy/health"},
		{"context path with trailing slash", "0.0.0.0:8080", "/proxy/", "http://127.0.0.1:8080/proxy/health"},
		{"empty context path", "0.0.0.0:8080", "", "http://127.0.0.1:8080/health"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := HealthURL(test.listening, test.contextPath)
			if err != nil {
				t.Fatalf("HealthURL(%q, %q) error: %v", test.listening, test.contextPath, err)
			}
			if got != test.want {
				t.Errorf("HealthURL(%q, %q) = %q, want %q", test.listening, test.contextPath, got, test.want)
			}
		})
	}
}

func TestHealthURLRejectsAddressWithoutPort(t *testing.T) {
	if _, err := HealthURL("0.0.0.0", "/"); err == nil {
		t.Error("HealthURL without a port returned no error")
	}
}

// writeConfig writes a minimal application.yml whose server block points at listening.
func writeConfig(t *testing.T, listening string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "application.yml")
	content := "server:\n  listening: \"" + listening + "\"\n  context-path: \"/\"\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

// The healthcheck must probe the port from the config, not a hardcoded one: the old
// probe hit :8080 while the deployment listened on :8082, so Docker marked a healthy
// container unhealthy.
func TestRunHealthcheckUsesConfiguredPort(t *testing.T) {
	var gotPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Write([]byte("OK"))
	}))
	defer upstream.Close()

	listening := strings.TrimPrefix(upstream.URL, "http://")
	if err := RunHealthcheck(writeConfig(t, listening), upstream.Client()); err != nil {
		t.Fatalf("RunHealthcheck error: %v", err)
	}
	if gotPath != "/health" {
		t.Errorf("probed path %q, want /health", gotPath)
	}
}

func TestRunHealthcheckFailsOnNonOKStatus(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer upstream.Close()

	listening := strings.TrimPrefix(upstream.URL, "http://")
	if err := RunHealthcheck(writeConfig(t, listening), upstream.Client()); err == nil {
		t.Error("RunHealthcheck returned no error for a 503")
	}
}

func TestRunHealthcheckFailsWhenNothingListens(t *testing.T) {
	upstream := httptest.NewServer(http.NotFoundHandler())
	listening := strings.TrimPrefix(upstream.URL, "http://")
	upstream.Close()

	if err := RunHealthcheck(writeConfig(t, listening), http.DefaultClient); err == nil {
		t.Error("RunHealthcheck returned no error with nothing listening")
	}
}

func TestRunHealthcheckFailsOnMissingConfig(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent.yml")
	if err := RunHealthcheck(missing, http.DefaultClient); err == nil {
		t.Error("RunHealthcheck returned no error for a missing config file")
	}
}
