package config

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/admission"
	"github.com/alanyangrice/agentgate/internal/core"
)

const valid = `
listen: ":9999"
sources:
  - {name: laptop, priority: interactive, key: k-laptop}
  - {name: swarm, priority: background, key_env: SWARM_KEY}
servers:
  - {id: s1, url: "http://localhost:9001", slots: 4, cache_tokens: 100000}
models: [m]
admission: {reply_reserve_tokens: 1024, headroom: 0.1}
upstream: {max_attempts: 5, idle_timeout: 90s}
`

func TestParseOrderingRoutingAndRedisSettings(t *testing.T) {
	text := strings.Replace(valid, "headroom: 0.1}", `headroom: 0.1, interactive_slots: 1,
  promote_after_seconds: 60, small_prompt_tokens: 2000, small_head_start_seconds: 10,
  wait_for_server_seconds: 240}
routing: {prompt_tokens_per_second: 5000, move_margin: 3}
redis: {url: "redis://localhost:6379/0", lease_ttl_seconds: 5}`, 1)
	cfg, err := Parse([]byte(text), env(map[string]string{"SWARM_KEY": "k-swarm"}))
	if err != nil {
		t.Fatal(err)
	}
	want := admission.Policy{
		ReplyReserveTokens: 1024, Headroom: 0.1, InteractiveSlots: 1,
		PromoteAfter: time.Minute, SmallTokens: 2000, SmallHeadStart: 10 * time.Second,
		PromptTokensPerSecond: 5000, MoveMargin: 3,
		WaitForServer: 4 * time.Minute,
	}
	if cfg.Admission != want {
		t.Errorf("admission: %+v, want %+v", cfg.Admission, want)
	}
	if cfg.RedisURL != "redis://localhost:6379/0" || cfg.LeaseTTL != 5*time.Second {
		t.Errorf("redis: url %q, lease %v", cfg.RedisURL, cfg.LeaseTTL)
	}
}

func TestParseWithoutRedis(t *testing.T) {
	cfg, err := Parse([]byte(valid), env(map[string]string{"SWARM_KEY": "k-swarm"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RedisURL != "" || cfg.LeaseTTL != 15*time.Second {
		t.Errorf("redis: url %q, lease %v, want no url and the 15 s default", cfg.RedisURL, cfg.LeaseTTL)
	}
}

func TestParseServersThatRegisterThemselves(t *testing.T) {
	// No server is listed: they are all expected to register.
	text := strings.Replace(valid, `servers:
  - {id: s1, url: "http://localhost:9001", slots: 4, cache_tokens: 100000}`, `registration: {key_env: SERVER_KEY, drop_after: 2s}`, 1)
	cfg, err := Parse([]byte(text), env(map[string]string{"SWARM_KEY": "k-swarm", "SERVER_KEY": "k-servers"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Servers) != 0 || cfg.ServerKey != "k-servers" || cfg.DropAfter != 2*time.Second {
		t.Errorf("servers %+v, server key %q, drop after %v; want none, k-servers, 2s", cfg.Servers, cfg.ServerKey, cfg.DropAfter)
	}
}

func env(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

func TestParse(t *testing.T) {
	cfg, err := Parse([]byte(valid), env(map[string]string{"SWARM_KEY": "k-swarm"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != ":9999" || cfg.MaxBodyBytes != 32<<20 || cfg.Admission.ReplyReserveTokens != 1024 {
		t.Errorf("unexpected config: %+v", cfg)
	}
	if got := cfg.Keys["k-laptop"]; got != (core.Source{Name: "laptop", Priority: core.Interactive}) {
		t.Errorf("laptop key maps to %+v", got)
	}
	if got := cfg.Keys["k-swarm"]; got != (core.Source{Name: "swarm", Priority: core.Background}) {
		t.Errorf("swarm key (from the environment) maps to %+v", got)
	}
	// Only max_attempts and idle_timeout are in the file. The rest get
	// their defaults.
	want := Upstream{
		MaxAttempts: 5, RetryBackoff: 250 * time.Millisecond, IdleTimeout: 90 * time.Second,
		StallTimeout: 30 * time.Second, SetAsideAfter: 3, SetAsideFor: 5 * time.Second,
	}
	if cfg.Upstream != want {
		t.Errorf("upstream: %+v, want %+v", cfg.Upstream, want)
	}
	if len(cfg.Servers) != 1 || cfg.Servers[0] != (core.Server{ID: "s1", URL: "http://localhost:9001", Slots: 4, CacheTokens: 100000}) {
		t.Errorf("servers: %+v", cfg.Servers)
	}
}

func TestParseShutdownTimeout(t *testing.T) {
	cfg, err := Parse([]byte(valid), env(map[string]string{"SWARM_KEY": "k-swarm"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ShutdownTimeout != 30*time.Second {
		t.Errorf("with no shutdown_timeout it is %v, want 30s", cfg.ShutdownTimeout)
	}
	text := strings.Replace(valid, "models:", "shutdown_timeout: 10m\nmodels:", 1)
	if cfg, err = Parse([]byte(text), env(map[string]string{"SWARM_KEY": "k-swarm"})); err != nil {
		t.Fatal(err)
	}
	if cfg.ShutdownTimeout != 10*time.Minute {
		t.Errorf("shutdown_timeout is %v, want the 10m that was written", cfg.ShutdownTimeout)
	}
}

func TestParseShutdownHandover(t *testing.T) {
	cfg, err := Parse([]byte(valid), env(map[string]string{"SWARM_KEY": "k-swarm"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ShutdownHandover != 5*time.Second {
		t.Errorf("with no shutdown_handover it is %v, want 5s", cfg.ShutdownHandover)
	}
	text := strings.Replace(valid, "models:", "shutdown_handover: 2s\nmodels:", 1)
	if cfg, err = Parse([]byte(text), env(map[string]string{"SWARM_KEY": "k-swarm"})); err != nil {
		t.Fatal(err)
	}
	if cfg.ShutdownHandover != 2*time.Second {
		t.Errorf("shutdown_handover is %v, want the 2s that was written", cfg.ShutdownHandover)
	}
}

func TestParseFailoverSettings(t *testing.T) {
	text := strings.Replace(valid, "idle_timeout: 90s", "idle_timeout: 90s, stall_timeout: 10s, set_aside_after: 5, set_aside_for: 30s", 1)
	cfg, err := Parse([]byte(text), env(map[string]string{"SWARM_KEY": "k-swarm"}))
	if err != nil {
		t.Fatal(err)
	}
	if up := cfg.Upstream; up.StallTimeout != 10*time.Second || up.SetAsideAfter != 5 || up.SetAsideFor != 30*time.Second {
		t.Errorf("upstream: %+v, want the three settings as written", up)
	}

	// The limit on silence in mid-reply is never the longer of the two:
	// it exists to be shorter than the one that allows for a long prompt.
	text = strings.Replace(valid, "idle_timeout: 90s", "idle_timeout: 5s", 1)
	if cfg, err = Parse([]byte(text), env(map[string]string{"SWARM_KEY": "k-swarm"})); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Upstream.StallTimeout; got != 5*time.Second {
		t.Errorf("with idle_timeout 5s and no stall_timeout, stall_timeout is %v, want 5s", got)
	}
}

func TestParseRejects(t *testing.T) {
	swarmKey := map[string]string{"SWARM_KEY": "k-swarm"}
	tests := []struct {
		name     string
		old, new string
		env      map[string]string
		wantErr  string
	}{
		{"a key_env that is not set", "", "", nil, `source "swarm": no key`},
		{"an unknown priority", "interactive", "urgent", swarmKey, "unknown priority"},
		{"two sources with one key", "key_env: SWARM_KEY", "key: k-laptop", swarmKey, "already used"},
		{"a server address without a scheme", `"http://localhost:9001"`, "localhost:9001", swarmKey, "not a full address"},
		{"a server with no slots", "slots: 4", "slots: 0", swarmKey, "above 0"},
		{"headroom of the whole cache", "headroom: 0.1", "headroom: 1", swarmKey, "headroom"},
		{"a misspelled setting", "listen:", "lisen:", swarmKey, "lisen"},
		{"more tries than makes sense", "max_attempts: 5", "max_attempts: 50", swarmKey, "max_attempts"},
		{"a time without a unit", "idle_timeout: 90s", "idle_timeout: 90", swarmKey, "time.Duration"},
		{"a negative limit on silence in mid-reply", "idle_timeout: 90s", "idle_timeout: 90s, stall_timeout: -1s", swarmKey, "stall_timeout"},
		{"a negative number of failures before a server is set aside", "idle_timeout: 90s", "idle_timeout: 90s, set_aside_after: -1", swarmKey, "set_aside_after"},
		{"a negative time aside", "idle_timeout: 90s", "idle_timeout: 90s, set_aside_for: -5s", swarmKey, "set_aside_for"},
		{"no server and no way to register one", `servers:
  - {id: s1, url: "http://localhost:9001", slots: 4, cache_tokens: 100000}`, "", swarmKey, "registration.key"},
		{"a server key that is also a source's key", "models:", "registration: {key: k-laptop}\nmodels:", swarmKey, "already used by a source"},
		{"a server key_env that is not set", "models:", "registration: {key_env: SERVER_KEY}\nmodels:", swarmKey, "SERVER_KEY"},
		{"a source with no name", "name: laptop", `name: ""`, swarmKey, "empty or used twice"},
		{"a server with no id", "id: s1", `id: ""`, swarmKey, "empty or used twice"},
		{"a negative reading speed", "models:", "routing: {prompt_tokens_per_second: -1}\nmodels:", swarmKey, "prompt_tokens_per_second"},
		{"a negative number of kept slots", "headroom: 0.1", "headroom: 0.1, interactive_slots: -1", swarmKey, "interactive_slots"},
		{"a negative wait for a server", "headroom: 0.1", "headroom: 0.1, wait_for_server_seconds: -1", swarmKey, "wait_for_server_seconds"},
		{"a negative time to stop in", "models:", "shutdown_timeout: -1s\nmodels:", swarmKey, "shutdown_timeout"},
		{"a negative handover", "models:", "shutdown_handover: -1s\nmodels:", swarmKey, "shutdown_handover"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(strings.Replace(valid, tt.old, tt.new, 1)), env(tt.env))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("got error %v, want one mentioning %q", err, tt.wantErr)
			}
		})
	}
}

// The example file is what the README tells people to run, so it must load.
func TestExampleConfigLoads(t *testing.T) {
	raw, err := os.ReadFile("../../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(raw, env(nil)); err != nil {
		t.Fatal(err)
	}
}
