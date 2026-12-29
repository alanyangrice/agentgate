// Package config reads the gateway's config file and checks it once, at
// startup, so the rest of the program can trust what it is given.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"os"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/alanyangrice/agentgate/internal/admission"
	"github.com/alanyangrice/agentgate/internal/core"
)

// Config is the checked content of the config file.
type Config struct {
	// Listen is the address the gateway serves on, such as ":8080".
	Listen string
	// Keys maps each gateway key to the source that owns it.
	Keys map[string]core.Source
	// Servers is the fixed list of model servers. It may be empty when
	// model servers register themselves.
	Servers []core.Server
	// ServerKey is the key a model server must send to register itself.
	// Empty means model servers cannot register.
	ServerKey string
	// DropAfter is how long a registered model server may send no
	// heartbeat before it is given no more requests.
	DropAfter time.Duration
	// Models is the list of model names the gateway reports.
	Models []string
	// Admission holds the numbers of the admission rule.
	Admission admission.Policy
	// MaxBodyBytes caps the size of a request body.
	MaxBodyBytes int64
	// Upstream holds the numbers for calls to model servers.
	Upstream Upstream
	// RedisURL is the address of the Redis that records the slots in use
	// and the dead letters. Empty means no Redis: the gateway then keeps
	// both in its own memory and log.
	RedisURL string
	// LeaseTTL is how long a gateway's slots stay held in Redis after
	// the gateway stops renewing them, which is what a crash looks like.
	LeaseTTL time.Duration
	// ShutdownTimeout is how long a gateway that is told to stop may take
	// to finish the requests it has. After it, the ones left are cut.
	ShutdownTimeout time.Duration
	// ShutdownHandover is how long a gateway that is told to stop still
	// takes new requests, while whoever sends them learns from its failing
	// health check to send them elsewhere. It is part of ShutdownTimeout.
	ShutdownHandover time.Duration
}

// Upstream says what the gateway does when a model server fails.
type Upstream struct {
	// MaxAttempts is how many times one request may be tried before the
	// gateway gives up on it.
	MaxAttempts int `yaml:"max_attempts"`
	// RetryBackoff is the longest wait before the second try. The wait
	// doubles for each try after that.
	RetryBackoff time.Duration `yaml:"retry_backoff"`
	// IdleTimeout is how long a model server may send nothing during a
	// streamed reply before it counts as failed.
	IdleTimeout time.Duration `yaml:"idle_timeout"`
	// StallTimeout is the same limit once the server has begun its
	// reply, when a long silence is no longer the reading of a prompt.
	StallTimeout time.Duration `yaml:"stall_timeout"`
	// SetAsideAfter is how many tries in a row must fail on a model
	// server before it is given no more requests for a while.
	SetAsideAfter int `yaml:"set_aside_after"`
	// SetAsideFor is how long that while is the first time. It doubles
	// each time the server fails the request that tries it afterwards.
	SetAsideFor time.Duration `yaml:"set_aside_for"`
}

type file struct {
	Listen  string `yaml:"listen"`
	Sources []struct {
		Name     string `yaml:"name"`
		Priority string `yaml:"priority"`
		Key      string `yaml:"key"`
		KeyEnv   string `yaml:"key_env"`
	} `yaml:"sources"`
	Servers []struct {
		ID          string `yaml:"id"`
		URL         string `yaml:"url"`
		Slots       int    `yaml:"slots"`
		CacheTokens int    `yaml:"cache_tokens"`
	} `yaml:"servers"`
	Registration struct {
		Key       string        `yaml:"key"`
		KeyEnv    string        `yaml:"key_env"`
		DropAfter time.Duration `yaml:"drop_after"`
	} `yaml:"registration"`
	Models    []string `yaml:"models"`
	Admission struct {
		ReplyReserveTokens    int     `yaml:"reply_reserve_tokens"`
		Headroom              float64 `yaml:"headroom"`
		InteractiveSlots      int     `yaml:"interactive_slots"`
		PromoteAfterSeconds   int     `yaml:"promote_after_seconds"`
		SmallPromptTokens     int     `yaml:"small_prompt_tokens"`
		SmallHeadStartSeconds int     `yaml:"small_head_start_seconds"`
		WaitForServerSeconds  int     `yaml:"wait_for_server_seconds"`
	} `yaml:"admission"`
	Routing struct {
		PromptTokensPerSecond float64 `yaml:"prompt_tokens_per_second"`
		MoveMargin            float64 `yaml:"move_margin"`
	} `yaml:"routing"`
	MaxBodyBytes     int64         `yaml:"max_body_bytes"`
	ShutdownTimeout  time.Duration `yaml:"shutdown_timeout"`
	ShutdownHandover time.Duration `yaml:"shutdown_handover"`
	Upstream         Upstream      `yaml:"upstream"`
	Redis            struct {
		URL             string `yaml:"url"`
		LeaseTTLSeconds int    `yaml:"lease_ttl_seconds"`
	} `yaml:"redis"`
}

// Load reads and checks the config file at path.
func Load(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	cfg, err := Parse(raw, os.Getenv)
	if err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// Parse checks config text. getenv supplies keys named by key_env.
func Parse(raw []byte, getenv func(string) string) (Config, error) {
	var f file
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true) // a misspelled setting is an error, not a silent default
	if err := dec.Decode(&f); err != nil {
		return Config{}, err
	}
	cfg := Config{
		Listen:       f.Listen,
		Keys:         make(map[string]core.Source),
		Models:       f.Models,
		MaxBodyBytes: f.MaxBodyBytes,
		Upstream:     f.Upstream,
		Admission: admission.Policy{
			ReplyReserveTokens: f.Admission.ReplyReserveTokens,
			Headroom:           f.Admission.Headroom,
			InteractiveSlots:   f.Admission.InteractiveSlots,
			PromoteAfter:       time.Duration(f.Admission.PromoteAfterSeconds) * time.Second,
			SmallTokens:        f.Admission.SmallPromptTokens,
			SmallHeadStart:     time.Duration(f.Admission.SmallHeadStartSeconds) * time.Second,
			WaitForServer:      time.Duration(f.Admission.WaitForServerSeconds) * time.Second,

			PromptTokensPerSecond: f.Routing.PromptTokensPerSecond,
			MoveMargin:            f.Routing.MoveMargin,
		},
		RedisURL:         f.Redis.URL,
		LeaseTTL:         time.Duration(f.Redis.LeaseTTLSeconds) * time.Second,
		ShutdownTimeout:  f.ShutdownTimeout,
		ShutdownHandover: f.ShutdownHandover,
	}
	if cfg.Listen == "" {
		cfg.Listen = ":8080"
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = 32 << 20
	}
	if cfg.ShutdownTimeout < 0 {
		return Config{}, errors.New("shutdown_timeout must not be negative")
	}
	if cfg.ShutdownTimeout == 0 {
		cfg.ShutdownTimeout = 30 * time.Second
	}
	if cfg.ShutdownHandover < 0 {
		return Config{}, errors.New("shutdown_handover must not be negative")
	}
	if cfg.ShutdownHandover == 0 {
		// Longer than the two seconds the front door takes to notice
		// with its own defaults (two failed checks, one a second).
		cfg.ShutdownHandover = 5 * time.Second
	}
	// The numbers below are placeholders until Alan decides them
	// (docs/open-questions.md, questions 2 and 9).
	up := &cfg.Upstream
	if up.MaxAttempts == 0 {
		up.MaxAttempts = 3
	}
	if up.RetryBackoff == 0 {
		up.RetryBackoff = 250 * time.Millisecond
	}
	if up.IdleTimeout == 0 {
		up.IdleTimeout = 2 * time.Minute
	}
	// Chosen on the fake servers and to be measured again on a real GPU
	// (docs/open-questions.md, questions 9 and 16).
	if up.StallTimeout == 0 {
		// Never longer than the limit it takes over from.
		up.StallTimeout = min(30*time.Second, up.IdleTimeout)
	}
	if up.SetAsideAfter == 0 {
		up.SetAsideAfter = 3
	}
	if up.SetAsideFor == 0 {
		up.SetAsideFor = 5 * time.Second
	}
	if up.MaxAttempts < 1 || up.MaxAttempts > 10 || up.RetryBackoff < 0 || up.IdleTimeout < 0 {
		return Config{}, errors.New("upstream: max_attempts must be from 1 to 10, and retry_backoff and idle_timeout must not be negative")
	}
	if up.StallTimeout < 0 || up.SetAsideAfter < 1 || up.SetAsideFor < 0 {
		return Config{}, errors.New("upstream: stall_timeout and set_aside_for must not be negative, and set_aside_after must be 1 or more")
	}
	if cfg.Admission.ReplyReserveTokens < 0 || cfg.Admission.Headroom < 0 || cfg.Admission.Headroom >= 1 {
		return Config{}, errors.New("admission: reply_reserve_tokens must be 0 or more and headroom from 0 up to 1")
	}
	if a := f.Admission; a.InteractiveSlots < 0 || a.PromoteAfterSeconds < 0 || a.SmallPromptTokens < 0 || a.SmallHeadStartSeconds < 0 || a.WaitForServerSeconds < 0 {
		return Config{}, errors.New("admission: interactive_slots, promote_after_seconds, small_prompt_tokens, small_head_start_seconds and wait_for_server_seconds must be 0 or more")
	}
	if f.Routing.PromptTokensPerSecond < 0 || f.Routing.MoveMargin < 0 {
		return Config{}, errors.New("routing: prompt_tokens_per_second and move_margin must be 0 or more")
	}
	if cfg.LeaseTTL < 0 {
		return Config{}, errors.New("redis: lease_ttl_seconds must be 0 or more")
	}
	if cfg.LeaseTTL == 0 {
		cfg.LeaseTTL = 15 * time.Second
	}

	if len(f.Sources) == 0 {
		return Config{}, errors.New("sources: at least one source with a key is needed")
	}
	names := make(map[core.SourceName]bool)
	for _, s := range f.Sources {
		name, err := core.ParseSourceName(s.Name)
		if err != nil || names[name] {
			return Config{}, fmt.Errorf("sources: name %q is empty or used twice", s.Name)
		}
		names[name] = true
		prio, err := core.ParsePriority(s.Priority)
		if err != nil {
			return Config{}, fmt.Errorf("source %q: %w", s.Name, err)
		}
		key := s.Key
		if s.KeyEnv != "" {
			key = getenv(s.KeyEnv)
		}
		if key == "" {
			return Config{}, fmt.Errorf("source %q: no key (set key, or key_env naming a non-empty variable)", s.Name)
		}
		if _, dup := cfg.Keys[key]; dup {
			return Config{}, fmt.Errorf("source %q: its key is already used by another source", s.Name)
		}
		cfg.Keys[key] = core.Source{Name: name, Priority: prio}
	}

	cfg.ServerKey, cfg.DropAfter = f.Registration.Key, f.Registration.DropAfter
	if f.Registration.KeyEnv != "" {
		cfg.ServerKey = getenv(f.Registration.KeyEnv)
		if cfg.ServerKey == "" {
			return Config{}, fmt.Errorf("registration: the variable %s named by key_env is empty", f.Registration.KeyEnv)
		}
	}
	if _, dup := cfg.Keys[cfg.ServerKey]; dup {
		return Config{}, errors.New("registration: its key is already used by a source")
	}
	if cfg.DropAfter < 0 {
		return Config{}, errors.New("registration: drop_after must not be negative")
	}
	if cfg.DropAfter == 0 {
		// A placeholder until Alan decides it (docs/open-questions.md,
		// question 10).
		cfg.DropAfter = 3 * time.Second
	}
	if len(f.Servers) == 0 && cfg.ServerKey == "" {
		return Config{}, errors.New("servers: list at least one model server, or set registration.key so that model servers can register themselves")
	}
	ids := make(map[core.ServerID]bool)
	for _, s := range f.Servers {
		id, err := core.ParseServerID(s.ID)
		if err != nil || ids[id] {
			return Config{}, fmt.Errorf("servers: id %q is empty or used twice", s.ID)
		}
		ids[id] = true
		if u, err := url.Parse(s.URL); err != nil || u.Scheme == "" || u.Host == "" {
			return Config{}, fmt.Errorf("server %q: url %q is not a full address such as http://host:port", s.ID, s.URL)
		}
		if s.Slots <= 0 || s.CacheTokens <= 0 {
			return Config{}, fmt.Errorf("server %q: slots and cache_tokens must be above 0", s.ID)
		}
		cfg.Servers = append(cfg.Servers, core.Server{ID: id, URL: s.URL, Slots: s.Slots, CacheTokens: s.CacheTokens})
	}
	return cfg, nil
}
