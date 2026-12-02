// Package config loads, env-overrides, and validates the proxy
// configuration. The config deliberately contains no credentials: the
// proxy forwards client Authorization headers verbatim and never stores
// API keys.
package config

import (
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// ExampleConfig is the fully annotated default configuration, served by
// `synapse init` so users get a self-documenting starting point. The
// repo-root config.example.yaml symlinks here (single source).
//
//go:embed example.yaml
var ExampleConfig string

// Config is the full proxy configuration tree.
type Config struct {
	Server        Server        `yaml:"server"`
	Upstream      Upstream      `yaml:"upstream"`
	Limits        Limits        `yaml:"limits"`
	UpstreamRetry UpstreamRetry `yaml:"upstream_retry"`
	ModelHealth   ModelHealth   `yaml:"model_health"`
	ToolEmulation ToolEmulation `yaml:"tool_emulation"`
	Passthrough   Passthrough   `yaml:"passthrough"`
	Timeouts      Timeouts      `yaml:"timeouts"`
	Shutdown      Shutdown      `yaml:"shutdown"`
	Log           Log           `yaml:"log"`
}

// Passthrough tunes the transparent routes (/v1/*, /api/v1/*,
// /api/anthropic/*). Their contract is to forward requests byte for byte;
// the switches here are the deliberate exceptions, each one a fix for a
// client shape the configured upstream rejects.
// ModelHealth remembers per-model upstream failures so a model the gateway
// cannot currently serve stops burning the retry budget on every request,
// and (optionally) is replaced by a configured fallback model.
//
// Background: the shared gateway rotates a model across upstream channels and
// only some of them serve every request shape. Measured 2026-10-10 with
// gpt-6.1-sol + tools: identical requests failed 0/8 in one stretch, then
// succeeded 20/20 minutes later, with one live failure window lasting at
// least 15 minutes. Retrying within such a window cannot succeed, so the
// proxy stops trying after `failure_threshold` consecutive channel-rotation
// failures and re-probes once per request during `cooldown`.
//
// Fallbacks are opt-in and empty by default: with none configured, requests
// for an unavailable model fail fast with the upstream's own error instead of
// being served by a different model without the caller asking.
type ModelHealth struct {
	// FailureThreshold is how many consecutive channel-rotation failures mark
	// a model unavailable. Default 2.
	FailureThreshold int `yaml:"failure_threshold"`
	// Cooldown is how long the mark lasts. Each request during it still makes
	// one upstream attempt (the recovery probe) but skips the retry budget.
	// Default 5m.
	Cooldown time.Duration `yaml:"cooldown"`
	// Fallbacks maps a model id to the model that serves its requests while it
	// is marked unavailable, e.g. {"gpt-6-sol": "gpt-6-luna"}. Keys are matched
	// case-insensitively. Empty (the default) means "do not substitute".
	Fallbacks map[string]string `yaml:"fallbacks"`
}

// ToolEmulation lets the proxy stand in for the upstream's missing
// "chat → responses routing": while a model is marked unavailable by
// model_health (i.e. its native tool calling is failing), the tools are
// described in the prompt instead of the `tools` field and the model's reply
// is parsed back into a real tool call. Applies to all three tool-bearing
// routes: /v1/responses (converted), the Anthropic mount, and the plain chat
// passthrough.
//
// This is a fidelity trade: the model sees tools as text, so it is only used
// for the ids listed here and only while those ids are failing. Leave
// `enabled` false (the default) to relay the upstream error instead.
type ToolEmulation struct {
	Enabled bool `yaml:"enabled"`
	// Models lists the ids emulation may apply to, e.g.
	// ["gpt-6-sol", "gpt-6.1-sol"]. Empty means "never".
	Models []string `yaml:"models"`
}

type Passthrough struct {
	// ModelQuirks rewrites request bodies for model families whose API
	// renamed or rejected a field the client sends (currently the gpt-6
	// family, see the dialect notes in internal/converter and
	// internal/server/normalize.go). Off by default: without it these
	// routes never touch the client's bytes.
	//
	// What it fixes, and only for the affected family:
	//   max_tokens → max_completion_tokens          (the family rejects max_tokens)
	//   reasoning_effort="none" injected when tools are present
	//                                              (tools × reasoning is rejected, and an omitted effort counts as non-none)
	//   temperature/top_p dropped while reasoning is on
	//                                              (sampling params are refused in that mode)
	//   thinking dropped, max_tokens renamed on the Anthropic mount
	ModelQuirks bool `yaml:"model_quirks"`
	// MaxRewriteBytes is the largest body the rewriter will touch: larger
	// requests are forwarded unrewritten (the retry buffer may still hold
	// them, that only affects retries). Default 8 MiB.
	MaxRewriteBytes int64 `yaml:"max_rewrite_bytes"`

	// ModelsDisplayName rewrites display_name in a models response, for
	// gateways whose catalogue puts a human description in that field and
	// omits the model id from it. Clients that render display_name — Claude
	// Desktop among them — then show descriptions and no identifier.
	// This is the one response body the transparent routes will rewrite.
	//
	//   ""        leave the response untouched (default)
	//   "id"      display_name = the model id
	//   "id-desc" display_name = "<id> — <original description>"
	ModelsDisplayName string `yaml:"models_display_name"`

	// ModelAliases maps a client-facing model id to the upstream id the proxy
	// actually sends. A request naming an alias is rewritten before anything
	// else reads the model — quirks, fallback substitution and takeover all
	// see the resolved id — and the alias is advertised in GET .../models so
	// a client can discover and select it.
	//
	// Keys should be Anthropic-shaped (claude-, sonnet-, opus-, haiku-):
	// Claude Desktop drops a configured model whose name carries none of
	// those markers, so a tier pointed at a non-Anthropic model has to be
	// addressed through an alias rather than by its real id.
	//
	// Resolution is one hop. A value that is itself a key is rejected, and an
	// id that is not a key is forwarded untouched.
	ModelAliases map[string]string `yaml:"model_aliases"`
}

// Server is the listener configuration.
type Server struct {
	Listen string `yaml:"listen"`
	TLS    TLS    `yaml:"tls"`
}

// TLS serves the listener over HTTPS — for agents that require an
// https:// base URL. It is independent of the upstream scheme:
// upstream.base_url keeps its own http:// or https:// as before.
type TLS struct {
	// Enabled serves server.listen over TLS. With CertFile/KeyFile unset,
	// a self-signed CA plus server certificate is generated on first start
	// and persisted under AutoDir (clients import the CA once).
	Enabled bool `yaml:"enabled"`
	// CertFile/KeyFile are PEM files for bring-your-own certificates
	// (Let's Encrypt, internal CA, mkcert). Both must be set together;
	// when set, nothing is generated.
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
	// AutoDir persists the generated CA and certificate. Empty means the
	// platform default (~/.config/synapse/tls).
	AutoDir string `yaml:"auto_dir"`
	// SANs are extra DNS names or IPs added to the generated certificate
	// (the defaults already cover localhost, the machine hostname, and
	// every interface IP). Ignored with CertFile/KeyFile.
	SANs []string `yaml:"sans"`
}

// Upstream is the target chat completions provider.
type Upstream struct {
	// BaseURL is everything before the completions path, e.g.
	// "http://127.0.0.1:8000/v1".
	BaseURL string `yaml:"base_url"`
	// Path is appended to BaseURL; defaults to /chat/completions.
	Path string `yaml:"path"`
	// ResponsesMode selects how POST /v1/responses is served:
	//   convert     (default) translate to chat completions upstream
	//   passthrough forward to the upstream's native /responses endpoint
	// Set passthrough when the provider already implements the Responses
	// API well; the proxy then adds only transport value (pooling,
	// cancellation, one endpoint) with zero semantic translation.
	ResponsesMode string `yaml:"responses_mode"`
	// AnthropicMode selects how POST /api/anthropic/v1/messages is served:
	//   passthrough (default) forward to the upstream's own Anthropic mount
	//   gpt6-tools            same, except requests that the upstream's
	//                         translator cannot serve — a gpt-6-family model
	//                         on a tool-bearing turn, where the translated
	//                         chat request carries max_tokens/thinking and no
	//                         reasoning_effort — are translated locally
	//                         (Anthropic ⇄ Chat) and sent to the chat route
	//                         with the family dialect applied.
	// The takeover falls back to passthrough for any body shape it does not
	// fully understand, so only the broken case changes behavior.
	AnthropicMode string `yaml:"anthropic_mode"`
}

// Anthropic mount modes.
const (
	// AnthropicModePassthrough forwards everything to the upstream's mount.
	AnthropicModePassthrough = "passthrough"
	// AnthropicModeGPT6Tools takes over the requests the upstream translator
	// cannot serve (see Upstream.AnthropicMode).
	AnthropicModeGPT6Tools = "gpt6-tools"
)

// URL returns the absolute completions endpoint.
func (u Upstream) URL() string {
	path := u.Path
	if path == "" {
		path = "/chat/completions"
	}
	return strings.TrimRight(u.BaseURL, "/") + path
}

// Limits bounds resource usage.
type Limits struct {
	// MaxConcurrency caps in-flight proxy requests; further requests
	// queue (backpressure). 0 — the default — means unlimited: the proxy
	// forwards and lets the upstream set the pace with its own 429s.
	MaxConcurrency int `yaml:"max_concurrency"`
	// MaxBodyBytes bounds the client request body the proxy holds, and the
	// upstream response body it parses. 0 — the default — means unlimited.
	//
	// Unlimited costs nothing on the transparent routes: they stream the body
	// and never hold it (measured 2026-12-02, a 100 MiB request moved peak RSS
	// by 0.7 MiB). It is not free on the converted /v1/responses route, which
	// must decode the whole document — every input string becomes a Go string
	// — and then marshal a translated second body: the same 100 MiB request
	// peaked at 542 MiB of RSS, 5.4x the input. That amplification is inherent
	// to translating the document (spooling the raw bytes to a file removes at
	// most one of the copies), so it is documented rather than capped. Set a
	// positive value to bound it; 67108864 restores the previous ceiling.
	MaxBodyBytes int `yaml:"max_body_bytes"`
	// MaxSSELine bounds one SSE data line. Not unlimited by default: the
	// parser holds a line at a time, and a single line is never a document.
	MaxSSELine int `yaml:"max_sse_line_bytes"`
}

// UpstreamRetry absorbs transient upstream 429s (a gateway's "too many
// concurrent requests") with bounded retries. A retry happens while the
// request keeps holding its user-queue and global slots, so the wait
// applies backpressure instead of piling more load on the upstream; only
// 429 responses are retried, and only before any byte reached the client.
type UpstreamRetry struct {
	// Enabled turns 429 absorption on. When false a 429 is relayed to the
	// client exactly as the upstream sent it.
	Enabled bool `yaml:"enabled"`
	// MaxAttempts is the total number of upstream attempts, the first one
	// included. 1 disables retrying.
	MaxAttempts int `yaml:"max_attempts"`
	// InitialBackoff doubles after each absorbed 429, capped at
	// MaxBackoff; an upstream Retry-After header overrides it (also capped).
	InitialBackoff time.Duration `yaml:"initial_backoff"`
	MaxBackoff     time.Duration `yaml:"max_backoff"`
	// Budget caps the total wall time spent waiting between attempts. A
	// retry that would start past the budget is not made and the last 429
	// is relayed.
	Budget time.Duration `yaml:"budget"`
	// BufferMaxBytes is the largest request body (by Content-Length) the
	// passthrough route buffers to stay replayable. Larger or length-less
	// bodies stream straight through and a 429 on them is not retried.
	BufferMaxBytes int `yaml:"buffer_max_bytes"`
}

// Timeouts tunes the HTTP server and upstream transport.
type Timeouts struct {
	Connect     time.Duration `yaml:"connect"`
	Request     time.Duration `yaml:"request"`
	Idle        time.Duration `yaml:"idle"`
	StreamWrite time.Duration `yaml:"stream_write"`
	HeaderWrite time.Duration `yaml:"header_write"`
	// BodyRead bounds how long a client may stay silent while delivering
	// its request body (an idle timeout: it refreshes on every read). The
	// server sets no ReadTimeout — streaming responses are long-lived by
	// design — so without this a client that stops mid-body pins the
	// handler, its connection, and the buffered body indefinitely.
	BodyRead time.Duration `yaml:"body_read"`
}

// Shutdown tunes graceful shutdown.
type Shutdown struct {
	Timeout time.Duration `yaml:"timeout"`
}

// Log tunes logging output.
type Log struct {
	Format string `yaml:"format"` // "json" | "text"
	Level  string `yaml:"level"`  // "debug" | "info" | "warn" | "error"
}

// Defaults returns the built-in configuration.
func Defaults() Config {
	return Config{
		Server:   Server{Listen: "0.0.0.0:8787"},
		Upstream: Upstream{BaseURL: "http://127.0.0.1:8000/v1", ResponsesMode: "convert", AnthropicMode: AnthropicModePassthrough},
		Limits: Limits{
			// No limits by default: this is a protocol translator, not a
			// policing gateway. Both stay configurable — see
			// Limits.MaxBodyBytes for what the converting route costs without
			// a cap, and set one on shared or internet-exposed deployments.
			MaxConcurrency: 0,
			MaxBodyBytes:   0,
			MaxSSELine:     16 << 20, // 16 MiB max SSE data line
		},
		UpstreamRetry: UpstreamRetry{
			Enabled:        true,
			MaxAttempts:    5,
			InitialBackoff: 1 * time.Second,
			MaxBackoff:     15 * time.Second,
			Budget:         60 * time.Second,
			BufferMaxBytes: 4 << 20, // 4 MiB: LLM JSON bodies fit; media uploads stream
		},
		ModelHealth: ModelHealth{
			FailureThreshold: 2,
			Cooldown:         5 * time.Minute,
		},
		Passthrough: Passthrough{
			ModelQuirks:     false,
			MaxRewriteBytes: 8 << 20, // 8 MiB: rewritten bodies are chat/anthropic JSON, not media
		},
		Timeouts: Timeouts{
			Connect:     10 * time.Second,
			Request:     30 * time.Minute,
			Idle:        5 * time.Minute,
			StreamWrite: 5 * time.Minute,
			HeaderWrite: 60 * time.Second,
			BodyRead:    2 * time.Minute,
		},
		Shutdown: Shutdown{Timeout: 30 * time.Second},
		Log:      Log{Format: "json", Level: "info"},
	}
}

// Load reads the YAML file (if path is non-empty), applies PROXY_*
// environment overrides, then validates. An empty path yields defaults
// plus env overrides.
func Load(path string) (Config, error) {
	cfg := Defaults()
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return cfg, fmt.Errorf("read config: %w", err)
		}
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			return cfg, fmt.Errorf("parse config %s: %w", path, err)
		}
	}
	applyEnv(&cfg)
	if err := Validate(&cfg); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// applyEnv overrides config values from PROXY_<SECTION>_<KEY> environment
// variables, e.g. PROXY_SERVER_LISTEN, PROXY_UPSTREAM_BASE_URL.
func applyEnv(cfg *Config) {
	if v := os.Getenv("PROXY_SERVER_LISTEN"); v != "" {
		cfg.Server.Listen = v
	}
	if v := os.Getenv("PROXY_SERVER_TLS_ENABLED"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			cfg.Server.TLS.Enabled = b
		}
	}
	if v := os.Getenv("PROXY_SERVER_TLS_CERT_FILE"); v != "" {
		cfg.Server.TLS.CertFile = v
	}
	if v := os.Getenv("PROXY_SERVER_TLS_KEY_FILE"); v != "" {
		cfg.Server.TLS.KeyFile = v
	}
	if v := os.Getenv("PROXY_SERVER_TLS_AUTO_DIR"); v != "" {
		cfg.Server.TLS.AutoDir = v
	}
	if v := os.Getenv("PROXY_SERVER_TLS_SANS"); v != "" {
		var sans []string
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				sans = append(sans, s)
			}
		}
		cfg.Server.TLS.SANs = sans
	}
	if v := os.Getenv("PROXY_UPSTREAM_BASE_URL"); v != "" {
		cfg.Upstream.BaseURL = v
	}
	if v := os.Getenv("PROXY_UPSTREAM_PATH"); v != "" {
		cfg.Upstream.Path = v
	}
	if v := os.Getenv("PROXY_UPSTREAM_RESPONSES_MODE"); v != "" {
		cfg.Upstream.ResponsesMode = v
	}
	if v := os.Getenv("PROXY_LIMITS_MAX_CONCURRENCY"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Limits.MaxConcurrency = n
		}
	}
	if v := os.Getenv("PROXY_LIMITS_MAX_BODY_BYTES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Limits.MaxBodyBytes = n
		}
	}
	if v := os.Getenv("PROXY_UPSTREAM_RETRY_ENABLED"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			cfg.UpstreamRetry.Enabled = b
		}
	}
	if v := os.Getenv("PROXY_UPSTREAM_RETRY_MAX_ATTEMPTS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.UpstreamRetry.MaxAttempts = n
		}
	}
	if v := os.Getenv("PROXY_UPSTREAM_RETRY_INITIAL_BACKOFF"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.UpstreamRetry.InitialBackoff = d
		}
	}
	if v := os.Getenv("PROXY_UPSTREAM_RETRY_MAX_BACKOFF"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.UpstreamRetry.MaxBackoff = d
		}
	}
	if v := os.Getenv("PROXY_UPSTREAM_RETRY_BUDGET"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.UpstreamRetry.Budget = d
		}
	}
	if v := os.Getenv("PROXY_UPSTREAM_RETRY_BUFFER_MAX_BYTES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.UpstreamRetry.BufferMaxBytes = n
		}
	}
	if v := os.Getenv("PROXY_UPSTREAM_ANTHROPIC_MODE"); v != "" {
		cfg.Upstream.AnthropicMode = v
	}
	if v := os.Getenv("PROXY_PASSTHROUGH_MODEL_QUIRKS"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			cfg.Passthrough.ModelQuirks = b
		}
	}
	if v := os.Getenv("PROXY_PASSTHROUGH_MAX_REWRITE_BYTES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Passthrough.MaxRewriteBytes = int64(n)
		}
	}
	if v := os.Getenv("PROXY_PASSTHROUGH_MODELS_DISPLAY_NAME"); v != "" {
		cfg.Passthrough.ModelsDisplayName = v
	}
	if v := os.Getenv("PROXY_TIMEOUTS_CONNECT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.Timeouts.Connect = d
		}
	}
	if v := os.Getenv("PROXY_TIMEOUTS_REQUEST"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.Timeouts.Request = d
		}
	}
	if v := os.Getenv("PROXY_TIMEOUTS_IDLE"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.Timeouts.Idle = d
		}
	}
	if v := os.Getenv("PROXY_TIMEOUTS_STREAM_WRITE"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.Timeouts.StreamWrite = d
		}
	}
	if v := os.Getenv("PROXY_TIMEOUTS_BODY_READ"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.Timeouts.BodyRead = d
		}
	}
	if v := os.Getenv("PROXY_SHUTDOWN_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.Shutdown.Timeout = d
		}
	}
	if v := os.Getenv("PROXY_LOG_FORMAT"); v != "" {
		cfg.Log.Format = v
	}
	if v := os.Getenv("PROXY_LOG_LEVEL"); v != "" {
		cfg.Log.Level = v
	}
}

// Validate reports configuration errors with actionable messages.
func Validate(cfg *Config) error {
	var errs []error

	if cfg.Server.Listen == "" {
		errs = append(errs, errors.New("server.listen must be set (e.g. \"0.0.0.0:8787\")"))
	}
	if (cfg.Server.TLS.CertFile == "") != (cfg.Server.TLS.KeyFile == "") {
		errs = append(errs, errors.New("server.tls.cert_file and server.tls.key_file must be set together"))
	}
	if cfg.Server.TLS.CertFile != "" {
		if !cfg.Server.TLS.Enabled {
			errs = append(errs, errors.New("server.tls.cert_file is set but server.tls.enabled is false"))
		}
		for name, f := range map[string]string{"cert_file": cfg.Server.TLS.CertFile, "key_file": cfg.Server.TLS.KeyFile} {
			if _, err := os.Stat(f); err != nil {
				errs = append(errs, fmt.Errorf("server.tls.%s %q is not readable: %v", name, f, err))
			}
		}
	}
	if cfg.Upstream.BaseURL == "" {
		errs = append(errs, errors.New("upstream.base_url must be set (e.g. \"http://127.0.0.1:8000/v1\")"))
	} else {
		u, err := url.Parse(cfg.Upstream.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, fmt.Errorf("upstream.base_url %q is not a valid http(s) URL", cfg.Upstream.BaseURL))
		}
	}
	if cfg.Upstream.ResponsesMode == "" {
		cfg.Upstream.ResponsesMode = "convert"
	}
	if cfg.Upstream.AnthropicMode == "" {
		cfg.Upstream.AnthropicMode = AnthropicModePassthrough
	}
	switch cfg.Upstream.AnthropicMode {
	case AnthropicModePassthrough, AnthropicModeGPT6Tools:
	default:
		errs = append(errs, fmt.Errorf("upstream.anthropic_mode must be %q or %q, got %q",
			AnthropicModePassthrough, AnthropicModeGPT6Tools, cfg.Upstream.AnthropicMode))
	}
	switch cfg.Upstream.ResponsesMode {
	case "convert", "passthrough":
	default:
		errs = append(errs, fmt.Errorf("upstream.responses_mode must be \"convert\" or \"passthrough\", got %q", cfg.Upstream.ResponsesMode))
	}
	if cfg.Limits.MaxConcurrency < 0 {
		errs = append(errs, errors.New("limits.max_concurrency must be >= 0 (0 = unlimited)"))
	}
	if cfg.Limits.MaxBodyBytes < 0 {
		errs = append(errs, errors.New("limits.max_body_bytes must be >= 0 (0 = unlimited)"))
	}
	if err := validateUpstreamRetry(cfg); err != nil {
		errs = append(errs, err)
	}
	if cfg.Passthrough.MaxRewriteBytes <= 0 {
		errs = append(errs, errors.New("passthrough.max_rewrite_bytes must be > 0 (e.g. 8388608)"))
	}
	if err := validateModelAliases(cfg); err != nil {
		errs = append(errs, err)
	}
	if cfg.Timeouts.Connect <= 0 {
		errs = append(errs, errors.New("timeouts.connect must be > 0 (e.g. 10s)"))
	}
	if cfg.Timeouts.Request <= 0 {
		errs = append(errs, errors.New("timeouts.request must be > 0 (e.g. 30m)"))
	}
	if cfg.Timeouts.Idle <= 0 {
		errs = append(errs, errors.New("timeouts.idle must be > 0 (e.g. 5m)"))
	}
	if cfg.Timeouts.StreamWrite <= 0 {
		errs = append(errs, errors.New("timeouts.stream_write must be > 0 (e.g. 5m)"))
	}
	if cfg.Timeouts.BodyRead <= 0 {
		errs = append(errs, errors.New("timeouts.body_read must be > 0 (e.g. 2m)"))
	}
	if cfg.Shutdown.Timeout <= 0 {
		errs = append(errs, errors.New("shutdown.timeout must be > 0 (e.g. 30s)"))
	}
	switch cfg.Log.Format {
	case "json", "text":
	default:
		errs = append(errs, fmt.Errorf("log.format must be \"json\" or \"text\", got %q", cfg.Log.Format))
	}
	switch cfg.Log.Level {
	case "debug", "info", "warn", "error":
	default:
		errs = append(errs, fmt.Errorf("log.level must be debug|info|warn|error, got %q", cfg.Log.Level))
	}

	return errors.Join(errs...)
}

// validateUpstreamRetry checks the 429-absorption section, enabled or not.
// validateModelAliases rejects an alias table that cannot be resolved in one
// hop: an empty side, a self-map, or a value that is itself a key (which would
// make the result depend on traversal order or close a cycle).
func validateModelAliases(cfg *Config) error {
	if len(cfg.Passthrough.ModelAliases) == 0 {
		return nil
	}
	keys := make(map[string]bool, len(cfg.Passthrough.ModelAliases))
	for from := range cfg.Passthrough.ModelAliases {
		keys[strings.TrimSpace(from)] = true
	}
	var errs []error
	for from, to := range cfg.Passthrough.ModelAliases {
		f, t := strings.TrimSpace(from), strings.TrimSpace(to)
		switch {
		case f == "" || t == "":
			errs = append(errs, fmt.Errorf("passthrough.model_aliases: %q → %q has an empty side", from, to))
		case f == t:
			errs = append(errs, fmt.Errorf("passthrough.model_aliases: %q maps to itself", from))
		case keys[t]:
			errs = append(errs, fmt.Errorf("passthrough.model_aliases: %q → %q points at another alias; resolution is one hop", from, t))
		}
	}
	return errors.Join(errs...)
}

func validateUpstreamRetry(cfg *Config) error {
	var errs []error
	r := cfg.UpstreamRetry
	if r.MaxAttempts < 1 {
		errs = append(errs, fmt.Errorf("upstream_retry.max_attempts must be >= 1, got %d", r.MaxAttempts))
	}
	if r.InitialBackoff <= 0 {
		errs = append(errs, errors.New("upstream_retry.initial_backoff must be > 0 (e.g. 1s)"))
	}
	if r.MaxBackoff < r.InitialBackoff {
		errs = append(errs, fmt.Errorf("upstream_retry.max_backoff (%s) must be >= initial_backoff (%s)", r.MaxBackoff, r.InitialBackoff))
	}
	if r.Budget <= 0 {
		errs = append(errs, errors.New("upstream_retry.budget must be > 0 (e.g. 60s)"))
	}
	if r.BufferMaxBytes < 0 {
		errs = append(errs, fmt.Errorf("upstream_retry.buffer_max_bytes must be >= 0 (0 = passthrough never buffers), got %d", r.BufferMaxBytes))
	}
	return errors.Join(errs...)
}

// Describe renders the effective config with secrets-free fields only
// (there are no secret fields by design).
func Describe(cfg *Config) string {
	b, _ := yaml.Marshal(cfg)
	return string(b)
}
