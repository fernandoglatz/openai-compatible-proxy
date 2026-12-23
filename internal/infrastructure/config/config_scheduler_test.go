package config

import (
	"os"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestSchedulerConfigParses(t *testing.T) {
	raw := `
scheduler:
  enabled: true
  max-concurrent: 1
  idle-timeout: 10s
  gated-paths:
    - /v1/chat/completions
    - /v1/completions
`
	var cfg Config
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}

	s := cfg.Scheduler
	if !s.Enabled {
		t.Errorf("Enabled = false, want true")
	}
	if s.IdleTimeout != 10*time.Second {
		t.Errorf("IdleTimeout = %v, want 10s", s.IdleTimeout)
	}
	if len(s.GatedPaths) != 2 || s.GatedPaths[0] != "/v1/chat/completions" {
		t.Errorf("GatedPaths = %v, unexpected", s.GatedPaths)
	}
}

func TestSchedulerHeartbeatConfigParses(t *testing.T) {
	raw := `
scheduler:
  enabled: true
  heartbeat-after: 15s
  heartbeat-interval: 10s
`
	var cfg Config
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}

	s := cfg.Scheduler
	if s.HeartbeatAfter != 15*time.Second {
		t.Errorf("HeartbeatAfter = %v, want 15s", s.HeartbeatAfter)
	}
	if s.HeartbeatInterval != 10*time.Second {
		t.Errorf("HeartbeatInterval = %v, want 10s", s.HeartbeatInterval)
	}
}

// The shipped config is what new deployments copy: it must gate every generation
// endpoint, or those requests bypass the scheduler and interleave with the active
// session's context.
func TestShippedConfigGatesEveryGenerationEndpoint(t *testing.T) {
	data, err := os.ReadFile("../../../conf/application.yml")
	if err != nil {
		t.Fatalf("read shipped config: %v", err)
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("unmarshal shipped config: %v", err)
	}

	gated := map[string]bool{}
	for _, path := range cfg.Scheduler.GatedPaths {
		gated[path] = true
	}

	for _, want := range []string{
		"/v1/chat/completions", "/v1/completions", "/v1/responses",
		"/v1/messages", "/api/v1/chat", "/api/chat", "/api/generate",
	} {
		if !gated[want] {
			t.Errorf("shipped gated-paths %v is missing %q", cfg.Scheduler.GatedPaths, want)
		}
	}
}
