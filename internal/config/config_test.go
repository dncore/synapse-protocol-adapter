package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTemp(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoad_DefaultsWhenNoFile(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Listen != "0.0.0.0:8787" {
		t.Fatalf("default listen wrong: %s", cfg.Server.Listen)
	}
	if cfg.Upstream.URL() != "http://127.0.0.1:8000/v1/chat/completions" {
		t.Fatalf("default upstream URL wrong: %s", cfg.Upstream.URL())
	}
}

func TestLoad_YAML(t *testing.T) {
	path := writeTemp(t, `
server:
  listen: "127.0.0.1:9999"
upstream:
  base_url: "http://llm:8000/v1"
  path: "/completions"
limits:
  max_concurrency: 42
timeouts:
  connect: 5s
  request: 10m
shutdown:
  timeout: 15s
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Listen != "127.0.0.1:9999" {
		t.Fatalf("listen: %s", cfg.Server.Listen)
	}
	if cfg.Upstream.URL() != "http://llm:8000/v1/completions" {
		t.Fatalf("upstream url: %s", cfg.Upstream.URL())
	}
	if cfg.Limits.MaxConcurrency != 42 || cfg.Timeouts.Connect != 5*time.Second ||
		cfg.Timeouts.Request != 10*time.Minute || cfg.Shutdown.Timeout != 15*time.Second {
		t.Fatalf("values wrong: %+v", cfg)
	}
}

func TestLoad_EnvOverridesFile(t *testing.T) {
	path := writeTemp(t, `
server:
  listen: "127.0.0.1:9999"
upstream:
  base_url: "http://file:8000/v1"
`)
	t.Setenv("PROXY_SERVER_LISTEN", "0.0.0.0:7777")
	t.Setenv("PROXY_UPSTREAM_BASE_URL", "http://env:9000/v1")
	t.Setenv("PROXY_LIMITS_MAX_CONCURRENCY", "7")

	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Listen != "0.0.0.0:7777" {
		t.Fatalf("env listen override failed: %s", cfg.Server.Listen)
	}
	if cfg.Upstream.BaseURL != "http://env:9000/v1" {
		t.Fatalf("env upstream override failed: %s", cfg.Upstream.BaseURL)
	}
	if cfg.Limits.MaxConcurrency != 7 {
		t.Fatalf("env concurrency override failed: %d", cfg.Limits.MaxConcurrency)
	}
}

func TestValidate_Errors(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*Config)
		want string
	}{
		{"no listen", func(c *Config) { c.Server.Listen = "" }, "server.listen"},
		{"bad url", func(c *Config) { c.Upstream.BaseURL = "not a url" }, "upstream.base_url"},
		{"bad scheme", func(c *Config) { c.Upstream.BaseURL = "ftp://x" }, "upstream.base_url"},
		{"negative concurrency", func(c *Config) { c.Limits.MaxConcurrency = -1 }, "max_concurrency"},
		{"zero connect", func(c *Config) { c.Timeouts.Connect = 0 }, "timeouts.connect"},
		{"bad log format", func(c *Config) { c.Log.Format = "syslog" }, "log.format"},
		{"bad responses_mode", func(c *Config) { c.Upstream.ResponsesMode = "both" }, "responses_mode"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Defaults()
			tc.mut(&cfg)
			err := Validate(&cfg)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error mentioning %q, got %v", tc.want, err)
			}
		})
	}
}

// 0 means unlimited and must validate cleanly.
func TestValidate_UnlimitedConcurrency(t *testing.T) {
	cfg := Defaults()
	cfg.Limits.MaxConcurrency = 0
	if err := Validate(&cfg); err != nil {
		t.Fatalf("max_concurrency 0 (unlimited) must validate, got %v", err)
	}
}

// Both limits default to "no limit": this is a protocol translator, not a
// policing gateway. A positive value restores a cap, and the SSE line bound
// stays, because a line is never a document.
func TestDefaults_NoLimits(t *testing.T) {
	cfg := Defaults()
	if cfg.Limits.MaxConcurrency != 0 || cfg.Limits.MaxBodyBytes != 0 {
		t.Fatalf("limits must default to unlimited, got concurrency=%d body=%d",
			cfg.Limits.MaxConcurrency, cfg.Limits.MaxBodyBytes)
	}
	if cfg.Limits.MaxSSELine != 16<<20 {
		t.Fatalf("limits.max_sse_line_bytes default = %d, want 16 MiB", cfg.Limits.MaxSSELine)
	}
	if err := Validate(&cfg); err != nil {
		t.Fatalf("defaults must validate: %v", err)
	}
}

// 0 is accepted on every route and in every mode. The converting route's
// memory amplification without a cap is documented (Limits.MaxBodyBytes), not
// turned into a startup error — refusing it would make the default config
// invalid, since responses_mode defaults to convert.
func TestValidate_MaxBodyBytes(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*Config)
		want string // "" = must validate
	}{
		{"default (unlimited)", func(c *Config) {}, ""},
		{"convert unlimited", func(c *Config) { c.Limits.MaxBodyBytes = 0 }, ""},
		{"convert one byte", func(c *Config) { c.Limits.MaxBodyBytes = 1 }, ""},
		{"passthrough unlimited", func(c *Config) {
			c.Upstream.ResponsesMode = "passthrough"
			c.Limits.MaxBodyBytes = 0
		}, ""},
		{"passthrough unlimited with gpt6-tools", func(c *Config) {
			c.Upstream.ResponsesMode = "passthrough"
			c.Upstream.AnthropicMode = AnthropicModeGPT6Tools
			c.Limits.MaxBodyBytes = 0
		}, ""},
		{"negative", func(c *Config) { c.Limits.MaxBodyBytes = -1 }, "max_body_bytes must be >= 0"},
		{"passthrough negative", func(c *Config) {
			c.Upstream.ResponsesMode = "passthrough"
			c.Limits.MaxBodyBytes = -1
		}, "max_body_bytes must be >= 0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Defaults()
			tc.mut(&cfg)
			err := Validate(&cfg)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("want valid, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error mentioning %q, got %v", tc.want, err)
			}
		})
	}
}

// PROXY_LIMITS_MAX_BODY_BYTES=0 must reach the config as 0 (unlimited) and
// keep the env > file > default precedence, on either route.
func TestLoad_EnvZeroBodyBytesOverridesFile(t *testing.T) {
	path := writeTemp(t, `
upstream:
  base_url: "http://file:8000/v1"
  responses_mode: passthrough
limits:
  max_body_bytes: 33554432
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Limits.MaxBodyBytes != 32<<20 {
		t.Fatalf("file value lost: %d", cfg.Limits.MaxBodyBytes)
	}

	t.Setenv("PROXY_LIMITS_MAX_BODY_BYTES", "0")
	cfg, err = Load(path)
	if err != nil {
		t.Fatalf("env=0 (unlimited) must load: %v", err)
	}
	if cfg.Limits.MaxBodyBytes != 0 {
		t.Fatalf("env override to 0 failed: %d", cfg.Limits.MaxBodyBytes)
	}

	// The same variable on the converting route — where 0 is the built-in
	// default — must load just as well.
	t.Setenv("PROXY_UPSTREAM_RESPONSES_MODE", "convert")
	cfg, err = Load(path)
	if err != nil {
		t.Fatalf("env=0 must load on the converting route: %v", err)
	}
	if cfg.Limits.MaxBodyBytes != 0 {
		t.Fatalf("env override lost on the converting route: %d", cfg.Limits.MaxBodyBytes)
	}
}

func TestLoad_ResponsesModeNormalizationAndEnv(t *testing.T) {
	// Empty normalizes to convert.
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Upstream.ResponsesMode != "convert" {
		t.Fatalf("empty mode must normalize to convert, got %q", cfg.Upstream.ResponsesMode)
	}

	// YAML value survives; env overrides it.
	path := writeTemp(t, "upstream:\n  base_url: http://x:1/v1\n  responses_mode: passthrough\n")
	cfg, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Upstream.ResponsesMode != "passthrough" {
		t.Fatalf("yaml mode lost: %q", cfg.Upstream.ResponsesMode)
	}

	t.Setenv("PROXY_UPSTREAM_RESPONSES_MODE", "convert")
	cfg, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Upstream.ResponsesMode != "convert" {
		t.Fatalf("env override failed: %q", cfg.Upstream.ResponsesMode)
	}
}

func TestLoad_MalformedYAML(t *testing.T) {
	path := writeTemp(t, "server: [unclosed")
	if _, err := Load(path); err == nil {
		t.Fatal("expected parse error")
	}
}

func TestLoad_TLSYAMLAndEnv(t *testing.T) {
	path := writeTemp(t, `
server:
  listen: "127.0.0.1:9999"
  tls:
    enabled: true
    sans: ["box.example.com", "10.1.2.3"]
upstream:
  base_url: "http://llm:8000/v1"
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Server.TLS.Enabled || len(cfg.Server.TLS.SANs) != 2 {
		t.Fatalf("tls yaml not parsed: %+v", cfg.Server.TLS)
	}

	t.Setenv("PROXY_SERVER_TLS_ENABLED", "false")
	t.Setenv("PROXY_SERVER_TLS_SANS", " other.example.com ,  10.9.8.7,")
	t.Setenv("PROXY_SERVER_TLS_AUTO_DIR", "/tmp/synapse-tls")
	cfg, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.TLS.Enabled {
		t.Fatal("env tls enabled override failed")
	}
	if cfg.Server.TLS.AutoDir != "/tmp/synapse-tls" {
		t.Fatalf("env auto_dir override failed: %q", cfg.Server.TLS.AutoDir)
	}
	want := []string{"other.example.com", "10.9.8.7"}
	if len(cfg.Server.TLS.SANs) != len(want) || cfg.Server.TLS.SANs[0] != want[0] || cfg.Server.TLS.SANs[1] != want[1] {
		t.Fatalf("env sans override failed: %v", cfg.Server.TLS.SANs)
	}
}

func TestValidate_TLSErrors(t *testing.T) {
	cert := filepath.Join(t.TempDir(), "cert.pem")
	if err := os.WriteFile(cert, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		mut  func(*Config)
		want string
	}{
		{"cert without key", func(c *Config) {
			c.Server.TLS = TLS{Enabled: true, CertFile: cert}
		}, "must be set together"},
		{"key without cert", func(c *Config) {
			c.Server.TLS = TLS{Enabled: true, KeyFile: cert}
		}, "must be set together"},
		{"missing file", func(c *Config) {
			c.Server.TLS = TLS{Enabled: true, CertFile: "/nonexistent/cert.pem", KeyFile: "/nonexistent/key.pem"}
		}, "is not readable"},
		{"files but disabled", func(c *Config) {
			c.Server.TLS = TLS{CertFile: cert, KeyFile: cert}
		}, "enabled is false"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Defaults()
			tc.mut(&cfg)
			err := Validate(&cfg)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error mentioning %q, got %v", tc.want, err)
			}
		})
	}

	// Present, readable files with enabled validate cleanly.
	cfg := Defaults()
	cfg.Server.TLS = TLS{Enabled: true, CertFile: cert, KeyFile: cert}
	if err := Validate(&cfg); err != nil {
		t.Fatalf("valid tls config rejected: %v", err)
	}
}

func TestValidate_UpstreamRetryErrors(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*Config)
		want string
	}{
		{"attempts below one", func(c *Config) { c.UpstreamRetry.MaxAttempts = 0 }, "max_attempts"},
		{"zero initial backoff", func(c *Config) { c.UpstreamRetry.InitialBackoff = 0 }, "initial_backoff"},
		{"max backoff below initial", func(c *Config) { c.UpstreamRetry.MaxBackoff = time.Millisecond }, "max_backoff"},
		{"zero budget", func(c *Config) { c.UpstreamRetry.Budget = 0 }, "budget"},
		{"negative buffer", func(c *Config) { c.UpstreamRetry.BufferMaxBytes = -1 }, "buffer_max_bytes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Defaults()
			tc.mut(&cfg)
			err := Validate(&cfg)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error mentioning %q, got %v", tc.want, err)
			}
		})
	}

	cfg := Defaults()
	if err := Validate(&cfg); err != nil {
		t.Fatalf("default upstream_retry rejected: %v", err)
	}
	if !cfg.UpstreamRetry.Enabled || cfg.UpstreamRetry.MaxAttempts != 5 ||
		cfg.UpstreamRetry.InitialBackoff != time.Second || cfg.UpstreamRetry.Budget != time.Minute {
		t.Fatalf("unexpected upstream_retry defaults: %+v", cfg.UpstreamRetry)
	}
}

func TestPassthroughDefaultsAndValidation(t *testing.T) {
	cfg := Defaults()
	if cfg.Passthrough.ModelQuirks {
		t.Fatal("passthrough.model_quirks must default to off: the route never rewrites semantics unless asked")
	}
	if cfg.Passthrough.MaxRewriteBytes != 8<<20 {
		t.Fatalf("passthrough.max_rewrite_bytes default = %d, want 8 MiB", cfg.Passthrough.MaxRewriteBytes)
	}
	if err := Validate(&cfg); err != nil {
		t.Fatalf("defaults must validate: %v", err)
	}
	cfg.Passthrough.MaxRewriteBytes = 0
	if err := Validate(&cfg); err == nil || !strings.Contains(err.Error(), "max_rewrite_bytes") {
		t.Fatalf("zero max_rewrite_bytes must be rejected, got %v", err)
	}
}

func TestAnthropicModeDefaultsAndValidation(t *testing.T) {
	cfg := Defaults()
	if cfg.Upstream.AnthropicMode != AnthropicModePassthrough {
		t.Fatalf("upstream.anthropic_mode must default to passthrough, got %q", cfg.Upstream.AnthropicMode)
	}
	if err := Validate(&cfg); err != nil {
		t.Fatalf("defaults must validate: %v", err)
	}
	cfg.Upstream.AnthropicMode = AnthropicModeGPT6Tools
	if err := Validate(&cfg); err != nil {
		t.Fatalf("gpt6-tools must validate: %v", err)
	}
	cfg.Upstream.AnthropicMode = "convert"
	if err := Validate(&cfg); err == nil || !strings.Contains(err.Error(), "anthropic_mode") {
		t.Fatalf("unknown mode must be rejected, got %v", err)
	}
}

func TestValidate_ModelAliases(t *testing.T) {
	cfg := Defaults()
	cfg.Passthrough.ModelAliases = map[string]string{
		"claude-sonnet-4-5": "deepseek-v4.1-flash",
		"claude-haiku-4-5":  "glm-5.3-flash",
	}
	if err := Validate(&cfg); err != nil {
		t.Fatalf("a one-hop table must validate: %v", err)
	}

	cfg.Passthrough.ModelAliases = map[string]string{"claude-sonnet-4-5": "claude-sonnet-4-5"}
	if err := Validate(&cfg); err == nil || !strings.Contains(err.Error(), "maps to itself") {
		t.Fatalf("self-map must be rejected, got %v", err)
	}

	// A → B → C would need two hops, and B → A would close a cycle; both are
	// rejected the same way.
	cfg.Passthrough.ModelAliases = map[string]string{
		"claude-sonnet-4-5": "claude-opus-4-5",
		"claude-opus-4-5":   "deepseek-v4.1-flash",
	}
	if err := Validate(&cfg); err == nil || !strings.Contains(err.Error(), "one hop") {
		t.Fatalf("chained aliases must be rejected, got %v", err)
	}

	cfg.Passthrough.ModelAliases = map[string]string{"claude-sonnet-4-5": "  "}
	if err := Validate(&cfg); err == nil || !strings.Contains(err.Error(), "empty side") {
		t.Fatalf("empty target must be rejected, got %v", err)
	}
}
