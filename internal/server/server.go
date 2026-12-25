// Package server wires the HTTP mux, handlers, graceful shutdown, and
// health/readiness semantics. The proxy endpoint is POST /v1/responses;
// everything else is operational surface.
package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/dncore/synapse-protocol-adapter/internal/completions"
	"github.com/dncore/synapse-protocol-adapter/internal/config"
	"github.com/dncore/synapse-protocol-adapter/internal/converter"
	"github.com/dncore/synapse-protocol-adapter/internal/metrics"
	"github.com/dncore/synapse-protocol-adapter/internal/middleware"
	"github.com/dncore/synapse-protocol-adapter/internal/responses"
	"github.com/dncore/synapse-protocol-adapter/internal/streaming"
	"github.com/dncore/synapse-protocol-adapter/internal/tlscert"
	"github.com/dncore/synapse-protocol-adapter/internal/upstream"
)

// Version is stamped from main.version at startup (main gets the build
// version via -ldflags "-X main.version=...").
var Version = "dev"

// Server owns the HTTP server lifecycle.
type Server struct {
	cfg     config.Config
	logger  *slog.Logger
	metrics *metrics.Registry
	client  *upstream.Client
	ready   atomic.Bool
	sem     chan struct{}
	// health remembers per-model channel-rotation failures so a model the
	// gateway cannot currently serve fails fast instead of burning the retry
	// budget on every request (see modelhealth.go).
	health  *modelHealth
	httpSrv *http.Server
	// tlsCert is the currently served certificate; swapped atomically on
	// SIGHUP so GetCertificate always hands out a consistent one.
	tlsCert atomic.Pointer[tls.Certificate]
	tlsCfg  *tls.Config
	// rawLn is the plain listener behind the dual-protocol accept loop;
	// closed at shutdown to release it (http.Server only tracks listeners
	// it accepted from itself).
	rawLn net.Listener
}

// New constructs the server. Call Run to start it.
func New(cfg config.Config, logger *slog.Logger, reg *metrics.Registry) *Server {
	s := &Server{
		cfg:     cfg,
		logger:  logger,
		metrics: reg,
		client:  upstream.NewClient(cfg),
		sem:     newSemaphore(cfg.Limits.MaxConcurrency),
		health:  newModelHealth(cfg.ModelHealth.FailureThreshold, cfg.ModelHealth.Cooldown),
	}
	s.ready.Store(true)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /ready", s.handleReady)
	mux.HandleFunc("GET /metrics", s.handleMetrics)
	mux.HandleFunc("GET /version", s.handleVersion)
	mux.HandleFunc("GET /{$}", s.handleIndex)
	// Clients configured in the provider's own path style hit /api/v1/*,
	// so both prefixes are served: /v1/responses and /api/v1/responses are
	// the same route, letting clients migrate by swapping the host only.
	if cfg.Upstream.ResponsesMode != "passthrough" {
		mux.HandleFunc("POST /v1/responses", s.handleResponses)
		mux.HandleFunc("POST /api/v1/responses", s.handleResponses)
	}
	// Everything else under the API prefixes transparently forwards to the
	// upstream (same method/path/query, streamed both ways). The more
	// specific /responses patterns win for the converted route.
	mux.HandleFunc("/v1/", s.handlePassthrough)
	mux.HandleFunc("/api/v1/", s.handlePassthrough)
	// Anthropic-protocol clients (ANTHROPIC_BASE_URL=http://host:port/api/anthropic)
	// hit /api/anthropic/*; gateways mount that protocol beside the
	// chat-completions base, so it forwards host-root-preserved.
	mux.HandleFunc("/api/anthropic/", s.handlePassthrough)
	// TLS bootstrap surface: the generated CA for download and a per-OS
	// import walkthrough. Read-only, registered only when TLS is on.
	if cfg.Server.TLS.Enabled {
		mux.HandleFunc("GET /ca.pem", s.handleCACert)
		mux.HandleFunc("GET /tls-help", s.handleTLSHelp)
	}

	// Middleware order (outermost first): RequestID assigns the ID so every
	// inner layer (including logs and panics) can reference it; AccessLog
	// wraps Recover so handler panics are logged within the access entry.
	handler := middleware.Recover(logger, func(t string) { s.metrics.ErrorsTotal.With(t).Inc() })(mux)
	handler = middleware.AccessLog(logger)(handler)
	handler = middleware.RequestID(handler)

	s.httpSrv = &http.Server{
		Handler: handler,
		// ReadTimeout/WriteTimeout are deliberately unset: streaming LLM
		// responses are long-lived by design. Per-request bounds come from
		// timeouts.request (context) and ResponseController write deadlines.
		ReadHeaderTimeout: cfg.Timeouts.HeaderWrite,
		IdleTimeout:       cfg.Timeouts.Idle,
		MaxHeaderBytes:    1 << 20,
		ConnState:         s.trackConns,
	}
	return s
}

// trackConns maintains the active_connections gauge across connection
// lifecycle transitions.
func (s *Server) trackConns(conn net.Conn, state http.ConnState) {
	switch state {
	case http.StateNew:
		s.metrics.ActiveConnections.Inc()
	case http.StateClosed, http.StateHijacked:
		s.metrics.ActiveConnections.Dec()
	}
}

// Run listens, serves, and blocks until SIGTERM/SIGINT (or ctx done), then
// drains gracefully.
func (s *Server) Run(ctx context.Context) error {
	// TLS material loads before the port opens so a certificate problem
	// fails startup outright instead of serving a broken listener.
	if s.cfg.Server.TLS.Enabled {
		mat, err := tlscert.Load(s.cfg.Server.TLS)
		if err != nil {
			return fmt.Errorf("server.tls: %w", err)
		}
		s.tlsCfg = s.makeTLSConfig()
		s.tlsCert.Store(&mat.Certificate)
		source := matSource(s.cfg.Server.TLS, mat)
		if mat.GeneratedCA {
			s.logger.Info("generated self-signed CA — import it into clients' trust stores (once)",
				"ca", mat.CACertPath,
				"help", "http(s)://<host>:<port>/tls-help walks every platform through it",
				"download", "GET /ca.pem",
				"curl", "--cacert "+mat.CACertPath,
				"node", "NODE_EXTRA_CA_CERTS="+mat.CACertPath,
				"python", "REQUESTS_CA_BUNDLE="+mat.CACertPath,
			)
		}
		s.logger.Info("tls enabled — listener auto-detects http and https per connection", "source", source)
	}

	ln, err := net.Listen("tcp", s.cfg.Server.Listen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", s.cfg.Server.Listen, err)
	}
	s.rawLn = ln
	s.logger.Info("listening",
		"addr", s.cfg.Server.Listen,
		"tls", s.dualProto(),
		"upstream", s.cfg.Upstream.URL(),
		"max_concurrency", s.cfg.Limits.MaxConcurrency,
		"max_body_bytes", s.cfg.Limits.MaxBodyBytes,
		"version", Version,
	)

	errCh := make(chan error, 1)
	go func() {
		// With TLS enabled the accept loop sniffs each connection's wire
		// protocol (plain Serve stays HTTP/1.1).
		if s.cfg.Server.TLS.Enabled {
			errCh <- s.serveDual(ln)
			return
		}
		errCh <- s.httpSrv.Serve(ln)
	}()

	sigCh := make(chan os.Signal, 3)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	if s.cfg.Server.TLS.Enabled {
		// SIGHUP reloads TLS material (re-signed leaf, new SANs) without
		// draining; `synapse tls add` sends it.
		signal.Notify(sigCh, syscall.SIGHUP)
	}
	for {
		shutdown := false
		select {
		case sig := <-sigCh:
			if sig == syscall.SIGHUP {
				s.reloadTLS()
				continue
			}
			s.logger.Info("shutdown signal received", "signal", sig.String())
			shutdown = true
		case <-ctx.Done():
			s.logger.Info("context canceled, shutting down")
			shutdown = true
		case err := <-errCh:
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		}
		if shutdown {
			return s.Shutdown()
		}
	}
}

// makeTLSConfig builds the per-connection TLS config. Certificates are
// served through GetCertificate so a SIGHUP can swap them without a
// restart. HTTP/2 is not offered: the dual-protocol path serves each
// connection via tls.Server, which bypasses ServeTLS's h2 setup —
// HTTP/1.1 on both protocols, which every client negotiates fine.
func (s *Server) makeTLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"http/1.1"},
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			if c := s.tlsCert.Load(); c != nil {
				return c, nil
			}
			return nil, errors.New("tls certificate not loaded")
		},
	}
}

// dualProto names the listener protocols for logs.
func (s *Server) dualProto() string {
	if s.cfg.Server.TLS.Enabled {
		return "http+https (auto per connection)"
	}
	return "false"
}

// serveDual accepts connections and serves each through the standard
// HTTP server after sniffing its wire protocol — one port, both
// protocols; plain-HTTP clients never see "Client sent an HTTP request
// to an HTTPS server" again.
func (s *Server) serveDual(ln net.Listener) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		go s.serveOneConn(conn)
	}
}

// serveOneConn peeks the first bytes: 0x16 0x03 is a TLS ClientHello
// (handshake, legacy version major 3); anything else is HTTP.
func (s *Server) serveOneConn(conn net.Conn) {
	// Bound the peek so a silent half-open connection cannot park here
	// forever; the HTTP server applies its own deadlines afterwards.
	_ = conn.SetReadDeadline(time.Now().Add(s.cfg.Timeouts.HeaderWrite))
	br := bufio.NewReaderSize(conn, 4096)
	head, err := br.Peek(2)
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil {
		_ = conn.Close()
		return
	}

	c := net.Conn(&sniffedConn{Conn: conn, r: br})
	if head[0] == 0x16 && head[1] == 0x03 {
		c = tls.Server(c, s.tlsCfg)
	}
	_ = s.httpSrv.Serve(&oneShotListener{conn: c})
}

// sniffedConn replays the peeked bytes on the first Read.
type sniffedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *sniffedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// oneShotListener yields exactly one connection, then reports closed —
// enough for http.Server.Serve to run its full per-connection loop
// (keep-alive, timeouts, ConnState metrics) on it.
type oneShotListener struct {
	conn net.Conn
	done bool
}

func (l *oneShotListener) Accept() (net.Conn, error) {
	if l.done {
		return nil, net.ErrClosed
	}
	l.done = true
	return l.conn, nil
}
func (l *oneShotListener) Close() error   { return nil }
func (l *oneShotListener) Addr() net.Addr { return l.conn.RemoteAddr() }

// reloadTLS re-reads the TLS material (which re-signs the leaf when SANs
// or host addresses drifted) and swaps the served certificate atomically.
// In-flight connections keep the certificate they negotiated.
func (s *Server) reloadTLS() {
	mat, err := tlscert.Load(s.cfg.Server.TLS)
	if err != nil {
		s.logger.Error("tls reload failed, keeping current certificate", "err", err.Error())
		return
	}
	s.tlsCert.Store(&mat.Certificate)
	s.logger.Info("tls certificate reloaded", "source", matSource(s.cfg.Server.TLS, mat))
}

// matSource names the certificate provenance for logs.
func matSource(cfg config.TLS, mat tlscert.Material) string {
	if cfg.CertFile != "" {
		return "cert " + cfg.CertFile
	}
	return "auto (" + mat.CACertPath + ")"
}

// Shutdown flips ready to false, stops accepting connections, waits for
// in-flight requests (including streams) up to the drain timeout, then
// force-closes and drops upstream idle connections.
func (s *Server) Shutdown() error {
	s.ready.Store(false)

	drainCtx, cancel := context.WithTimeout(context.Background(), s.cfg.Shutdown.Timeout)
	defer cancel()

	if err := s.httpSrv.Shutdown(drainCtx); err != nil {
		s.logger.Warn("graceful shutdown deadline exceeded, forcing close", "err", err.Error())
		_ = s.httpSrv.Close()
	}
	// Release the dual-protocol accept loop: http.Server only closes
	// listeners it accepted from itself, and this one is ours.
	if s.rawLn != nil {
		_ = s.rawLn.Close()
	}
	s.client.CloseIdleConnections()
	s.logger.Info("shutdown complete",
		"active_connections", s.metrics.ActiveConnections.Value())
	return nil
}

// --- operational handlers ---

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	if !s.ready.Load() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "shutting_down"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	var sb strings.Builder
	s.metrics.WriteText(&sb)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, sb.String())
}

func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"version": Version})
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"service": "synapse",
		"version": Version,
		"endpoints": []string{
			"POST /v1/responses",
			"GET /health",
			"GET /ready",
			"GET /metrics",
			"GET /version",
		},
	})
}

// --- the proxy endpoint ---

// newSemaphore returns a counting channel of size n, or nil when n <= 0
// (unlimited — acquireSlot becomes a no-op).
func newSemaphore(n int) chan struct{} {
	if n <= 0 {
		return nil
	}
	return make(chan struct{}, n)
}

// acquireSlot bounds concurrency with a semaphore; blocking acquire
// applies backpressure and honors client cancellation while queued. It
// returns nil when the client went away before a slot freed up.
func (s *Server) acquireSlot(r *http.Request) func() {
	if s.sem == nil { // unlimited
		return func() {}
	}
	select {
	case s.sem <- struct{}{}:
		return func() { <-s.sem }
	case <-r.Context().Done():
		s.metrics.ErrorsTotal.With("client_canceled").Inc()
		return nil
	}
}

// idleBodyReader refreshes the connection's read deadline before every body
// read, turning SetReadDeadline's absolute deadline into an idle timeout.
type idleBodyReader struct {
	io.ReadCloser
	rc   *http.ResponseController
	idle time.Duration
}

func (b *idleBodyReader) Read(p []byte) (int, error) {
	_ = b.rc.SetReadDeadline(time.Now().Add(b.idle))
	return b.ReadCloser.Read(p)
}

// guardRequestBody bounds how long a client may stay silent while delivering
// its request body. The server sets no ReadTimeout (streaming responses are
// long-lived by design) and SetReadDeadline is absolute, so the deadline is
// refreshed per read: a slow-but-progressing upload is never cut off, while a
// client that stops mid-body fails after timeouts.body_read instead of
// pinning the handler, its connection, and the buffered body until the
// process restarts. The returned func clears the deadline; call it when the
// handler is done.
//
// Connections that cannot carry a read deadline keep their body unchanged.
func (s *Server) guardRequestBody(w http.ResponseWriter, r *http.Request) (io.ReadCloser, func()) {
	rc := http.NewResponseController(w)
	return &idleBodyReader{ReadCloser: r.Body, rc: rc, idle: s.cfg.Timeouts.BodyRead},
		func() { _ = rc.SetReadDeadline(time.Time{}) }
}

// handleResponses is the whole protocol conversion pipeline.
func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	s.metrics.RequestsTotal.Inc()
	s.metrics.ActiveRequests.Inc()
	defer s.metrics.ActiveRequests.Dec()

	guardedBody, unbindBodyRead := s.guardRequestBody(w, r)
	defer unbindBodyRead()
	r.Body = guardedBody

	release := s.acquireSlot(r)
	if release == nil {
		return // client went away while queued
	}
	defer release()

	body, err := upstream.ReadAllWithLimit(r.Body, int64(s.cfg.Limits.MaxBodyBytes))
	if err != nil {
		s.writeProxyError(w, http.StatusRequestEntityTooLarge, "request body exceeds proxy limit")
		s.metrics.ErrorsTotal.With("body_too_large").Inc()
		return
	}
	s.metrics.BytesInTotal.Add(int64(len(body)))

	var req responses.Request
	if err := json.Unmarshal(body, &req); err != nil {
		s.writeProxyError(w, http.StatusBadRequest, "invalid Responses API request JSON: "+err.Error())
		s.metrics.ErrorsTotal.With("bad_request").Inc()
		return
	}

	// Per-request lifetime. This context is the cancellation pipeline:
	// client disconnect (r.Context) or request timeout aborts the upstream
	// call; a mid-stream client write failure cancels it explicitly.
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.Timeouts.Request)
	defer cancel()

	// A model the gateway has been failing may have a configured fallback.
	// Substitution happens BEFORE the conversion: the converted body carries
	// the model id, so rewriting it afterwards would leave the upstream call
	// on the failing model. Opt-in: empty map = never.
	hasTools := len(req.Tools) > 0
	substituted := false
	if sub, ok := s.substitutedModel(req.Model, hasTools); ok {
		s.metrics.ModelFallbackTotal.With(req.Model).Inc()
		s.logger.Warn("model marked unavailable; serving with its configured fallback",
			"request_id", middleware.RequestIDOf(r), "from", req.Model, "to", sub)
		req.Model = sub
		substituted = true
	}

	chatReq, err := converter.ConvertRequest(&req)
	if err != nil {
		s.writeProxyError(w, http.StatusBadRequest, err.Error())
		s.metrics.ErrorsTotal.With("bad_request").Inc()
		return
	}

	// No fallback configured for a model whose native tool calling is known
	// to be failing: carry the tools in the prompt instead (opt-in). The
	// upstream call becomes non-streaming, because the protocol reply has to
	// be complete before it can be parsed.
	emulating := false
	if !substituted && s.shouldEmulate(req.Model, hasTools) {
		if converter.EmulateToolProtocol(chatReq) {
			emulating = true
			chatReq.Stream = false
			chatReq.StreamOptions = nil
			s.metrics.ToolEmulationTotal.With(req.Model).Inc()
			s.logger.Warn("emulating tool calls in the prompt (upstream tool calling unavailable)",
				"request_id", middleware.RequestIDOf(r), "model", req.Model,
				"tools", len(req.Tools))
		}
	}
	chatBody, err := json.Marshal(chatReq)
	if err != nil {
		s.writeProxyError(w, http.StatusInternalServerError, "internal conversion error")
		s.metrics.ErrorsTotal.With("internal").Inc()
		return
	}

	upStart := time.Now()
	// The converted body is already in memory, so the attempt is always
	// replayable: a transient upstream 429 is absorbed with bounded
	// retries while this request keeps its queue and global slots.
	attempt := func() (*http.Response, error) {
		return s.client.Do(ctx, chatBody, r.Header, req.Stream && !emulating)
	}
	// Emulated requests are not health-tracked: their success is our own
	// prompting, not evidence that the upstream's tool calling recovered.
	healthModel := healthKey(req.Model, hasTools)
	if emulating {
		healthModel = ""
	}
	resp, err := s.doUpstreamRetry(ctx, r, "convert", true, healthModel, attempt)
	if err != nil {
		s.metrics.UpstreamErrorsTotal.With(classifyUpstreamError(err)).Inc()
		s.metrics.ErrorsTotal.With("upstream").Inc()
		if r.Context().Err() != nil {
			return // client gone; nothing to write to
		}
		if errors.Is(err, context.DeadlineExceeded) {
			s.writeProxyError(w, http.StatusGatewayTimeout, "upstream request timed out")
			return
		}
		s.writeProxyError(w, http.StatusBadGateway, "upstream request failed: "+err.Error())
		return
	}
	defer resp.Body.Close()
	s.metrics.UpstreamConnections.Inc()
	s.metrics.UpstreamDuration.Observe(time.Since(upStart).Seconds())

	if resp.StatusCode >= 400 {
		s.metrics.UpstreamErrorsTotal.With(fmt.Sprintf("http_%dxx", resp.StatusCode/100)).Inc()
		if resp.StatusCode == http.StatusTooManyRequests && s.cfg.UpstreamRetry.Enabled {
			// A 429 that survived the retry budget (or attempts=1): relay
			// it with Retry-After so client SDK backoff engages.
			s.rejectUpstream429(w, resp)
			return
		}
		s.forwardUpstreamError(w, resp)
		return
	}

	if emulating {
		s.respondEmulated(w, r, ctx, cancel, resp, &req, start)
		return
	}
	if req.Stream {
		s.metrics.StreamingRequests.Inc()
		s.streamResponse(w, r, ctx, cancel, resp, &req, chatReq, start)
	} else {
		s.encodedResponse(w, resp, &req, start)
	}
}

// respondEmulated parses the protocol reply of an emulated request, converts
// a parsed tool call into a real one, and then travels the ordinary response
// paths — synthesized as chat SSE when the client asked for a stream, so the
// existing transformers do the rest.
func (s *Server) respondEmulated(w http.ResponseWriter, r *http.Request, ctx context.Context, cancel context.CancelFunc, resp *http.Response, req *responses.Request, start time.Time) {
	body, err := upstream.ReadAllWithLimit(resp.Body, int64(s.cfg.Limits.MaxBodyBytes))
	if err != nil {
		s.writeProxyError(w, http.StatusBadGateway, "upstream response unreadable or too large")
		s.metrics.UpstreamErrorsTotal.With("body_read").Inc()
		return
	}
	_ = resp.Body.Close()

	var chat completions.Response
	if err := json.Unmarshal(body, &chat); err != nil {
		s.writeProxyError(w, http.StatusBadGateway, "upstream returned malformed JSON")
		s.metrics.UpstreamErrorsTotal.With("malformed_json").Inc()
		return
	}

	if len(chat.Choices) > 0 {
		content := chat.Choices[0].Message.Content.String
		if name, args, ok := converter.ParseEmulatedToolCall(content); ok {
			id := emulatedCallID()
			if converter.ApplyEmulatedToolCall(&chat, id, name, args) {
				s.metrics.ToolEmulationParsedTotal.Inc()
				s.logger.Info("emulated tool call parsed from the model's reply",
					"request_id", middleware.RequestIDOf(r), "model", req.Model,
					"tool", name, "call_id", id)
			}
		} else if strings.TrimSpace(content) == "" {
			// A protocol reply that is neither a tool call nor text would
			// otherwise reach the client as an empty turn; say so instead.
			s.logger.Warn("emulated reply carried neither a tool call nor text",
				"request_id", middleware.RequestIDOf(r), "model", req.Model)
		}
	}

	if req.Stream {
		s.metrics.StreamingRequests.Inc()
		synth := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(bytes.NewReader(converter.SynthesizeChatSSE(&chat))),
		}
		s.streamResponse(w, r, ctx, cancel, synth, req, nil, start)
		return
	}
	s.writeConvertedResponse(w, &chat, resp, req, start)
}

// encodedResponse handles the non-streaming path.
func (s *Server) encodedResponse(w http.ResponseWriter, resp *http.Response, req *responses.Request, start time.Time) {
	body, err := upstream.ReadAllWithLimit(resp.Body, int64(s.cfg.Limits.MaxBodyBytes))
	if err != nil {
		s.writeProxyError(w, http.StatusBadGateway, "upstream response unreadable or too large")
		s.metrics.UpstreamErrorsTotal.With("body_read").Inc()
		return
	}

	var chat completions.Response
	if err := json.Unmarshal(body, &chat); err != nil {
		s.writeProxyError(w, http.StatusBadGateway, "upstream returned malformed JSON")
		s.metrics.UpstreamErrorsTotal.With("malformed_json").Inc()
		return
	}

	s.writeConvertedResponse(w, &chat, resp, req, start)
}

// writeConvertedResponse converts a complete chat response into the Responses
// shape and writes it (the non-streaming half of both the ordinary and the
// emulated paths).
func (s *Server) writeConvertedResponse(w http.ResponseWriter, chat *completions.Response, resp *http.Response, req *responses.Request, start time.Time) {
	out := converter.ConvertResponse(chat, req)
	outJSON, err := json.Marshal(out)
	if err != nil {
		s.writeProxyError(w, http.StatusInternalServerError, "internal conversion error")
		return
	}

	upstream.ForwardResponseHeaders(w.Header(), resp.Header)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	n, _ := w.Write(outJSON)
	s.metrics.BytesOutTotal.Add(int64(n))
	s.observeToolCalls(out.Output)
	s.metrics.ResponsesTotal.Inc()
	s.metrics.RequestDuration.Observe(time.Since(start).Seconds())
}

// inBandRejectionStatus maps the gateway's in-band error frame to the HTTP
// status the client should see. It exists so a rejection that arrives before
// any output can be answered with a status code rather than a dead stream: an
// in-stream error event is invisible to some clients, an HTTP status is not.
//
// The classification reads the frame's own text, since the gateway signals a
// permission refusal as "forbidden" and a spent budget with rate/quota wording.
// Matching stays on explicit phrases rather than bare "limit" so that a fatal
// "context length limit exceeded" is not turned into a retriable 429.
//
// Quota wording is tested BEFORE the permission words, because the gateway does
// not keep the two signals apart: a spent monthly budget arrives as
// {"type":"forbidden","message":"Monthly quota exceeded"} (measured 2026-10-15).
// Matching "forbidden" first would call that a permission refusal, and clients
// treat 403 as permanent — Codex retries it five times and then drops the turn —
// when the real verdict is "budget spent, comes back next month", which is 429.
func inBandRejectionStatus(err *completions.ErrorBody) int {
	hay := strings.ToLower(err.Type + " " + err.Code + " " + err.Message)
	switch {
	case strings.Contains(hay, "too many requests"), strings.Contains(hay, "rate limit"),
		strings.Contains(hay, "rate_limit"), strings.Contains(hay, "quota"):
		return http.StatusTooManyRequests
	case strings.Contains(hay, "forbidden"), strings.Contains(hay, "permission"),
		strings.Contains(hay, "unauthorized"), strings.Contains(hay, "access denied"):
		return http.StatusForbidden
	// The gateway's streamed wrapper for a provider-side request validation
	// refusal: 200 + {"error":{"message":"Provider returned 422",
	// "http_status":422}} (measured 2026-12-22; the provider's own body read
	// "missing field `text`" about a content part). The request itself is
	// malformed, not the channel, so answer 400 — a status clients do not
	// spend their retry budget on for a body that would fail identically.
	// Matching the status is structural; the exact message is the fallback
	// for a frame that omits http_status.
	case isProviderValidationFrame(err):
		return http.StatusBadRequest
	default:
		return http.StatusBadGateway
	}
}

// isProviderValidationFrame reports whether an in-band error frame is the
// gateway's status-only wrapper for a provider-side request validation
// refusal (a 422 from the provider, streamed as HTTP 200 + first frame
// {"message":"Provider returned 422","http_status":422}). The frame carries
// no detail: the provider's own explanation ("missing field `arguments`",
// measured 2026-12-25) is discarded by the gateway in stream mode.
func isProviderValidationFrame(err *completions.ErrorBody) bool {
	return err != nil && (err.HTTPStatus == http.StatusUnprocessableEntity ||
		strings.TrimSpace(err.Message) == "Provider returned 422")
}

// providerValidationRecoveryTimeout bounds the non-streaming replay that
// recovers a provider's validation message (and, if the replay unexpectedly
// succeeds, its answer). A schema refusal answers immediately; a timeout or
// failure simply leaves the generic gateway sentence as the message.
const providerValidationRecoveryTimeout = 15 * time.Second

// recoverProviderValidation replays the converted chat request with
// stream:false. The gateway attaches the provider's real error text only to
// a non-streaming response; its streamed refusal is the bare "Provider
// returned 422". The replay either returns that detail message, or — if the
// provider accepts it — the completed chat response for the caller to serve
// as a stream. Both outcomes are best-effort: "" / nil means keep the
// original in-band message.
func (s *Server) recoverProviderValidation(ctx context.Context, chatReq *completions.Request, header http.Header) (string, *completions.Response) {
	probe := *chatReq
	probe.Stream = false
	probe.StreamOptions = nil
	body, err := json.Marshal(&probe)
	if err != nil {
		return "", nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, providerValidationRecoveryTimeout)
	defer cancel()
	resp, err := s.client.Do(probeCtx, body, header, false)
	if err != nil {
		return "", nil
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		msg, _, _ := upstreamErrorDetails(resp)
		if msg == "" || msg == "Provider returned 422" {
			return "", nil
		}
		return msg, nil
	}
	// An upstream that ignores stream:false streams again; its first frame
	// is the same rejection we already have, so do not parse it as JSON.
	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		return "", nil
	}
	raw, err := upstream.ReadAllWithLimit(resp.Body, int64(s.cfg.Limits.MaxBodyBytes))
	if err != nil {
		return "", nil
	}
	var chat completions.Response
	if err := json.Unmarshal(raw, &chat); err != nil || len(chat.Choices) == 0 {
		return "", nil
	}
	return "", &chat
}

// peekFirstFrameTimeout bounds how long the stream's opening frame is awaited
// before the client is committed to a 200 SSE response.
//
// The gateway answers a rejection with 200 + an error frame as the stream's
// FIRST frame, and it rejects before calling a model, so that frame is quick
// (measured 16-38 ms for a permission refusal). A healthy stream's opening
// frame is the model's first token — waiting for it is what the client was
// doing anyway. Waiting for a *stalled* upstream is not: the old behaviour of
// sending headers immediately let the client's own timeouts apply, so the peek
// gives up rather than holding a dead connection open.
const peekFirstFrameTimeout = 2 * time.Second

// streamResponse pumps the upstream SSE stream, converting each chunk and
// flushing per event. Backpressure is implicit: a blocked write to the
// client stops this loop reading upstream, propagating TCP backpressure
// to the provider without buffering.
//
// The opening frame is read before the client is committed to a 200 SSE
// response, so an upstream rejection carried by that frame is answered with an
// HTTP status instead. Codex CLI 0.162.1 ignores in-stream error events
// completely: given `200 + event: error` it retries the identical request five
// times and then fails the turn with "stream closed before response.completed"
// (measured 2026-10-13), which the user experiences as a turn that silently
// stops. An HTTP status is visible to every client.
func (s *Server) streamResponse(w http.ResponseWriter, r *http.Request, ctx context.Context, cancel context.CancelFunc, resp *http.Response, req *responses.Request, chatReq *completions.Request, start time.Time) {
	rc := http.NewResponseController(w)
	defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()

	streamer := converter.NewStreamer(req)

	// One goroutine owns the upstream reader, so the opening frame can be
	// awaited with a bound without racing the loop below for the same body.
	type frame struct {
		data string
		err  error
	}
	frames := make(chan frame, 1)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		reader := streaming.NewReader(resp.Body, s.cfg.Limits.MaxSSELine)
		for {
			data, err := reader.Next()
			select {
			case frames <- frame{data, err}:
			case <-stop:
				// The handler is done with this stream. Keep reading to the
				// end anyway: the body is fed through the channel-rotation
				// pump (startSSEFrameClassifier), which blocks writing into
				// the pipe being read here, so abandoning it mid-way would
				// strand that goroutine. Nothing is written to the client.
				for err == nil {
					_, err = reader.Next()
				}
				return
			}
			if err != nil {
				return
			}
		}
	}()
	next := func() (string, error) {
		select {
		case f := <-frames:
			return f.data, f.err
		case <-stop:
			return "", io.EOF
		}
	}

	// Peek the opening frame. Only an SSE body is peeked: anything else is not
	// a chat stream and keeps the old pass-through behaviour.
	var pending *completions.StreamChunk
	var peekErr error
	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		bound := time.NewTimer(peekFirstFrameTimeout)
		defer bound.Stop()
	peek:
		for {
			var data string
			var err error
			select {
			case f := <-frames:
				data, err = f.data, f.err
			case <-bound.C:
				break peek // slow upstream: commit to SSE and stream as before
			case <-r.Context().Done():
				s.metrics.ErrorsTotal.With("canceled").Inc()
				return
			}
			if err != nil {
				if errors.Is(err, streaming.ErrDone) || errors.Is(err, io.EOF) {
					break peek // empty stream: the normal path below finishes it
				}
				if r.Context().Err() != nil {
					s.metrics.ErrorsTotal.With("canceled").Inc()
					return
				}
				peekErr = err
				break peek
			}
			if data == "" {
				continue
			}
			var chunk completions.StreamChunk
			if err := json.Unmarshal([]byte(data), &chunk); err != nil {
				// Keep-alive noise in front of the real stream: skip it, as
				// the main loop does.
				s.logger.Warn("skipping malformed upstream chunk",
					"request_id", middleware.RequestIDOf(r), "bytes", len(data))
				continue
			}
			pending = &chunk
			break peek
		}

		// The stream failed before producing anything, so there is no response
		// to report one in.
		if peekErr != nil {
			s.metrics.UpstreamErrorsTotal.With("stream_broken").Inc()
			s.writeProxyError(w, http.StatusBadGateway,
				"upstream stream failed before any output: "+peekErr.Error())
			return
		}

		// In-band rejection (HTTP 200 + {"error":...} frame): the gateway
		// refusing the model or the quota. Nothing has been written, so the
		// client gets a status it can act on instead of a stream that dies
		// without ever carrying a completion.
		if pending != nil && pending.Error != nil && pending.Error.Message != "" {
			status := inBandRejectionStatus(pending.Error)
			msg := pending.Error.Message
			if chatReq != nil && isProviderValidationFrame(pending.Error) {
				// The gateway's streamed 422 frame is the bare sentence
				// "Provider returned 422": the provider's real message only
				// rides a non-streaming response. Replay without streaming
				// to recover it — and if the replay succeeds after all,
				// serve the completion instead of failing a valid turn.
				detail, chat := s.recoverProviderValidation(ctx, chatReq, r.Header)
				if chat != nil {
					s.logger.Info("provider validation frame recovered via non-streaming replay",
						"request_id", middleware.RequestIDOf(r), "model", req.Model)
					synth := &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
						Body:       io.NopCloser(bytes.NewReader(converter.SynthesizeChatSSE(chat))),
					}
					s.streamResponse(w, r, ctx, cancel, synth, req, nil, start)
					return
				}
				if detail != "" {
					msg = detail
				}
			}
			s.metrics.UpstreamErrorsTotal.With("stream_in_band_error").Inc()
			s.logger.Warn("upstream rejected request in-band before any output",
				"request_id", middleware.RequestIDOf(r), "status", status,
				"error_type", pending.Error.Type, "code", pending.Error.Code)
			s.writeProxyError(w, status, msg)
			return
		}
	}

	upstream.ForwardResponseHeaders(w.Header(), resp.Header)
	sw := streaming.NewWriter(w)
	sw.Start()
	s.metrics.ResponsesTotal.Inc()
	firstByte := true

	writeEvent := func(ev *responses.Event) bool {
		// Per-write deadline: stream_write bounds client stall time, not
		// total stream duration — a healthy 30-minute generation must not
		// trip it.
		_ = rc.SetWriteDeadline(time.Now().Add(s.cfg.Timeouts.StreamWrite))
		if err := sw.WriteEvent(ev.Type, ev); err != nil {
			// Client vanished or write deadline hit: abort upstream now.
			cancel()
			s.metrics.ErrorsTotal.With("client_canceled").Inc()
			return false
		}
		if firstByte {
			s.metrics.FirstByteLatency.Observe(time.Since(start).Seconds())
			firstByte = false
		}
		return true
	}

	// salvage closes a failed mid-stream turn that already produced output:
	// the client keeps what it received instead of losing the whole turn to a
	// client that requires a terminal completion. A turn with no output keeps
	// the error event alone.
	salvage := func() {
		if !streamer.Produced() {
			return
		}
		for _, ev := range streamer.Finish() {
			if !writeEvent(ev) {
				return
			}
		}
	}

	// feed handles one upstream chunk; a false return ends the stream.
	feed := func(chunk *completions.StreamChunk) bool {
		if chunk.Error != nil && chunk.Error.Message != "" {
			s.metrics.UpstreamErrorsTotal.With("stream_in_band_error").Inc()
			s.logger.Warn("upstream rejected request in-band",
				"request_id", middleware.RequestIDOf(r),
				"error_type", chunk.Error.Type, "code", chunk.Error.Code)
			_ = sw.WriteEvent("error", map[string]any{
				"type": "error",
				"error": map[string]any{
					"code":    orDefault(chunk.Error.Code, "upstream_error"),
					"message": chunk.Error.Message,
					"type":    orDefault(chunk.Error.Type, "upstream_error"),
				},
			})
			salvage()
			return false
		}
		for _, ev := range streamer.Feed(chunk) {
			if !writeEvent(ev) {
				return false
			}
		}
		return true
	}

	if pending != nil && !feed(pending) {
		return
	}

	for {
		data, err := next()
		if err != nil {
			if errors.Is(err, streaming.ErrDone) || errors.Is(err, io.EOF) {
				break // normal end ([DONE]) or upstream closed cleanly
			}
			if ctx.Err() != nil || r.Context().Err() != nil {
				s.metrics.ErrorsTotal.With("canceled").Inc()
				return
			}
			s.metrics.UpstreamErrorsTotal.With("stream_broken").Inc()
			// SSE headers are already sent; signal failure in-band.
			_ = sw.WriteEvent("error", map[string]any{
				"type":  "error",
				"error": map[string]any{"code": "upstream_error", "message": "upstream stream terminated unexpectedly: " + err.Error()},
			})
			salvage()
			return
		}
		if data == "" {
			continue
		}

		var chunk completions.StreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			// Skip keep-alive noise rather than killing a live stream.
			s.logger.Warn("skipping malformed upstream chunk",
				"request_id", middleware.RequestIDOf(r), "bytes", len(data))
			continue
		}

		if !feed(&chunk) {
			return
		}
	}

	for _, ev := range streamer.Finish() {
		if !writeEvent(ev) {
			return
		}
	}
	if final := streamer.FinalResponse(); final != nil {
		s.observeToolCalls(final.Output)
	}
	s.metrics.RequestDuration.Observe(time.Since(start).Seconds())
}

// forwardUpstreamError relays an HTTP-level upstream error to the client,
// reshaping the body into a Responses-style error while preserving status.
func (s *Server) forwardUpstreamError(w http.ResponseWriter, resp *http.Response) {
	msg, errType, errCode := upstreamErrorDetails(resp)

	out := map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    errType,
			"code":    errCode,
		},
	}
	upstream.ForwardResponseHeaders(w.Header(), resp.Header)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_ = json.NewEncoder(w).Encode(out)
}

// upstreamErrorDetails reads an upstream error body (bounded) and extracts
// the human message plus OpenAI-style type/code, accepting the OpenAI
// envelope {"error":…}, the FastAPI/gateway {"detail":…} envelope (a plain
// string or an object with message/type/code), or raw text.
func upstreamErrorDetails(resp *http.Response) (msg, errType, errCode string) {
	body, _ := upstream.ReadAllWithLimit(resp.Body, 1<<20)

	var parsed completions.Error
	_ = json.Unmarshal(body, &parsed)
	msg = parsed.Error.Message
	if msg == "" {
		var detail struct {
			Detail json.RawMessage `json:"detail"`
		}
		if json.Unmarshal(body, &detail) == nil && len(detail.Detail) > 0 {
			var s string
			if json.Unmarshal(detail.Detail, &s) == nil {
				msg = s
			} else {
				var obj struct {
					Message string `json:"message"`
					Type    string `json:"type"`
					Code    string `json:"code"`
				}
				if json.Unmarshal(detail.Detail, &obj) == nil {
					msg = obj.Message
					if parsed.Error.Type == "" {
						parsed.Error.Type = obj.Type
					}
					if parsed.Error.Code == "" {
						parsed.Error.Code = obj.Code
					}
				}
			}
		}
	}
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	return msg, orDefault(parsed.Error.Type, "upstream_error"), orDefault(parsed.Error.Code, strconv.Itoa(resp.StatusCode))
}

// upstreamErrorMessage is upstreamErrorDetails for callers that only need
// the human-readable message.
func upstreamErrorMessage(resp *http.Response) string {
	msg, _, _ := upstreamErrorDetails(resp)
	return msg
}

// writeProxyError emits a Responses-shaped error produced by the proxy
// itself, with OpenAI-conventional error type values.
func (s *Server) writeProxyError(w http.ResponseWriter, status int, msg string) {
	errType := "server_error"
	switch {
	case status == http.StatusTooManyRequests:
		errType = "rate_limit_error"
	case status >= 400 && status < 500:
		errType = "invalid_request_error"
	case status == http.StatusBadGateway || status == http.StatusGatewayTimeout:
		errType = "upstream_error"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    errType,
			"code":    strconv.Itoa(status),
		},
	})
}

func (s *Server) observeToolCalls(items []responses.Item) {
	n := 0
	for _, it := range items {
		if it.Type == "function_call" {
			n++
		}
	}
	if n > 0 {
		s.metrics.ToolCallsTotal.Add(int64(n))
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// classifyUpstreamError buckets transport failures into low-cardinality
// metric labels.
func classifyUpstreamError(err error) string {
	var netErr net.Error
	switch {
	case errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		return "transport"
	}
}
