package server

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dncore/synapse-protocol-adapter/internal/config"
	"github.com/dncore/synapse-protocol-adapter/internal/metrics"
)

func newTestLogger() *slog.Logger        { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
func newTestRegistry() *metrics.Registry { return metrics.NewRegistry() }

func newPassthroughTestServer(t *testing.T, upstreamHandler http.Handler) (*httptest.Server, *httptest.Server) {
	t.Helper()
	up := httptest.NewServer(upstreamHandler)
	t.Cleanup(up.Close)

	s := newTestServer(t, up.URL)
	proxy := httptest.NewServer(s.httpSrv.Handler)
	t.Cleanup(proxy.Close)
	return proxy, up
}

func TestPassthrough_PostBodyByteExact(t *testing.T) {
	var gotBody, gotMethod, gotAuth, gotPath string
	proxy, _ := newPassthroughTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotAuth = r.Method, r.URL.Path, r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"id":"c1","choices":[{"message":{"content":"ok"}}]}`))
	}))

	body := `{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":false}`
	req, _ := http.NewRequest("POST", proxy.URL+"/v1/chat/completions?api-version=2", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer pt-key")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if gotMethod != "POST" || gotPath != "/chat/completions" {
		t.Fatalf("upstream saw %s %s", gotMethod, gotPath)
	}
	if gotAuth != "Bearer pt-key" {
		t.Fatalf("Authorization not forwarded: %q", gotAuth)
	}
	if gotBody != body {
		t.Fatalf("request body modified:\n got %q\nwant %q", gotBody, body)
	}
	got, _ := io.ReadAll(resp.Body)
	if string(got) != `{"id":"c1","choices":[{"message":{"content":"ok"}}]}` {
		t.Fatalf("response body modified: %s", got)
	}
}

func TestPassthrough_QueryForwarded(t *testing.T) {
	var gotQuery string
	proxy, _ := newPassthroughTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		_, _ = w.Write([]byte("ok"))
	}))

	resp, err := http.Get(proxy.URL + "/v1/models?limit=10&foo=a%20b")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if gotQuery != "limit=10&foo=a%20b" {
		t.Fatalf("query lost or re-encoded: %q", gotQuery)
	}
}

func TestPassthrough_GetModels(t *testing.T) {
	var gotMethod, gotPath string
	proxy, _ := newPassthroughTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m1"}]}`))
	}))

	resp, err := http.Get(proxy.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if gotMethod != "GET" || gotPath != "/models" {
		t.Fatalf("upstream saw %s %s", gotMethod, gotPath)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestPassthrough_ErrorVerbatim(t *testing.T) {
	// With 429 absorption off, the passthrough contract is absolute: the
	// upstream's status, headers, and body pass through byte for byte.
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Upstream-Trace", "t-42")
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limited","code":"429"}}`))
	}))
	t.Cleanup(up.Close)
	cfg := testConfig(up.URL)
	cfg.UpstreamRetry.Enabled = false
	s := New(cfg, newTestLogger(), newTestRegistry())
	proxy := httptest.NewServer(s.httpSrv.Handler)
	t.Cleanup(proxy.Close)

	resp, err := http.Post(proxy.URL+"/v1/chat/completions", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 429 {
		t.Fatalf("status rewritten: %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Upstream-Trace") != "t-42" {
		t.Fatalf("upstream response headers lost")
	}
	got, _ := io.ReadAll(resp.Body)
	if string(got) != `{"error":{"message":"rate limited","code":"429"}}` {
		t.Fatalf("error body must pass through verbatim, got: %s", got)
	}
}

// The passthrough route must relay the upstream's Content-Type: strict
// clients (Claude Code's auto-mode classifier among them) refuse to treat
// a 200 with no media type as a live response, while the converter routes
// set their own type and stay unaffected.
func TestPassthrough_ContentTypePreserved(t *testing.T) {
	cases := []struct {
		name  string
		ctype string
		body  string
	}{
		{"streaming", "text/event-stream; charset=utf-8", "event: ping\ndata: {}\n\n"},
		{"non-streaming", "application/json", `{"id":"c1"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proxy, _ := newPassthroughTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.ctype)
				w.WriteHeader(200)
				_, _ = io.WriteString(w, tc.body)
			}))

			resp, err := http.Post(proxy.URL+"/v1/chat/completions", "application/json", strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if got := resp.Header.Get("Content-Type"); got != tc.ctype {
				t.Fatalf("Content-Type = %q, want %q (upstream value must pass through)", got, tc.ctype)
			}
		})
	}
}

func TestPassthrough_StreamingPerChunkFlush(t *testing.T) {
	second := make(chan struct{})
	firstSeen := make(chan struct{})
	proxy, _ := newPassthroughTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: first\n\n")
		fl.Flush()
		<-firstSeen // hold the second event until the client proves it got the first
		_, _ = io.WriteString(w, "data: second\n\n")
		fl.Flush()
		close(second)
	}))

	req, _ := http.NewRequest("POST", proxy.URL+"/v1/chat/completions", strings.NewReader(`{"stream":true}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	sc := bufio.NewScanner(resp.Body)
	if !sc.Scan() || sc.Text() != "data: first" {
		t.Fatalf("first event not delivered before second was written: %q", sc.Text())
	}
	close(firstSeen)

	select {
	case <-second:
	case <-time.After(5 * time.Second):
		t.Fatal("second event never arrived")
	}
	for sc.Scan() {
		if sc.Text() == "data: second" {
			return // success: true incremental delivery
		}
	}
	t.Fatal("second event lost")
}

func TestPassthrough_ClientDisconnectCancelsUpstream(t *testing.T) {
	var canceled atomic.Int32
	proxy, _ := newPassthroughTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
		canceled.Add(1)
	}))

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", proxy.URL+"/v1/chat/completions", strings.NewReader(`{}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	cancel()

	deadline := time.Now().Add(5 * time.Second)
	for canceled.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if canceled.Load() == 0 {
		t.Fatal("upstream request not canceled after client disconnect")
	}
}

func TestPassthrough_LargeBodyUnbuffered(t *testing.T) {
	// A multi-MiB request body must stream through without proxy-side
	// buffering limits applying (max_body_bytes guards the parsed
	// /v1/responses route only).
	var got int64
	proxy, _ := newPassthroughTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		got = n
		w.WriteHeader(200)
	}))

	big := strings.NewReader(strings.Repeat("x", 8<<20)) // 8 MiB
	resp, err := http.Post(proxy.URL+"/v1/chat/completions", "application/json", big)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got != 8<<20 {
		t.Fatalf("body truncated or buffered: got %d bytes upstream", got)
	}
}

// limits.max_body_bytes: 0 (the default) must change nothing about forwarding
// on the transparent routes: the body is streamed, never held, so unlimited
// costs no memory and loses no bytes.
func TestPassthrough_UnlimitedBodyBytesStillStreams(t *testing.T) {
	var got int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		got = n
		w.WriteHeader(200)
	}))
	t.Cleanup(up.Close)

	cfg := testConfig(up.URL)
	cfg.Upstream.ResponsesMode = "passthrough"
	cfg.Limits.MaxBodyBytes = 0
	s := New(cfg, newTestLogger(), newTestRegistry())
	proxy := httptest.NewServer(s.httpSrv.Handler)
	t.Cleanup(proxy.Close)

	// Larger than every buffer budget (upstream_retry.buffer_max_bytes), so a
	// body held anywhere would show up as truncation or as a rewrite.
	const size = 8 << 20
	body := strings.Repeat("y", size)
	resp, err := http.Post(proxy.URL+"/v1/responses", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if got != size {
		t.Fatalf("body truncated or buffered with max_body_bytes=0: got %d bytes upstream", got)
	}
}

// With max_body_bytes unlimited (0, the default) the Anthropic takeover still
// needs a positive budget to hold the body it must decode to elect a route.
// It falls back to the rewrite budget rather than deciding on a body it was
// willing to hold without one.
func TestBufferRequestBody_TakeoverBudgetWhenUnlimited(t *testing.T) {
	cfg := testConfig("http://127.0.0.1:1/")
	cfg.Upstream.AnthropicMode = config.AnthropicModeGPT6Tools
	cfg.Limits.MaxBodyBytes = 0
	// No retry buffer and no rewriter: the fallback budget is the only thing
	// that can make an eligible body buffered at all.
	cfg.UpstreamRetry.Enabled = false
	cfg.Passthrough.ModelQuirks = false
	cfg.Passthrough.ModelAliases = nil
	s := New(cfg, newTestLogger(), newTestRegistry())

	small := strings.Repeat("x", 1024)
	r := httptest.NewRequest(http.MethodPost, "/api/anthropic/v1/messages", strings.NewReader(small))
	got, err := s.bufferRequestBody(r)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(got)) != int64(len(small)) {
		t.Fatalf("takeover-eligible body not buffered at max_body_bytes=0: got %d of %d bytes",
			len(got), len(small))
	}

	// Above the fallback budget: not buffered, so the takeover declines and
	// the request streams through untouched.
	big := strings.Repeat("x", int(cfg.Passthrough.MaxRewriteBytes)+1)
	r = httptest.NewRequest(http.MethodPost, "/api/anthropic/v1/messages", strings.NewReader(big))
	got, err = s.bufferRequestBody(r)
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("body above the fallback budget was buffered (%d bytes)", len(got))
	}
}

func TestMetrics_PassthroughCounter(t *testing.T) {
	proxy, _ := newPassthroughTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	http.Get(proxy.URL + "/v1/models")
	http.Get(proxy.URL + "/v1/models")

	m, err := http.Get(proxy.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(m.Body)
	m.Body.Close()
	if !strings.Contains(string(body), "protocol_proxy_passthrough_requests_total 2") {
		t.Fatalf("passthrough counter missing or wrong:\n%s", string(body)[:min(400, len(body))])
	}
}

func TestResponsesMode_Passthrough(t *testing.T) {
	// In passthrough mode POST /v1/responses must reach the upstream's
	// native /responses endpoint unconverted.
	var gotPath string
	var gotBody string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		_, _ = w.Write([]byte(`{"object":"response","id":"resp_native"}`))
	}))
	defer up.Close()

	cfg := testConfig(up.URL)
	cfg.Upstream.ResponsesMode = "passthrough"
	logger := newTestLogger()
	s := New(cfg, logger, newTestRegistry())
	proxy := httptest.NewServer(s.httpSrv.Handler)
	defer proxy.Close()

	body := `{"model":"m","input":"hi","stream":false}`
	resp, err := http.Post(proxy.URL+"/v1/responses", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)

	if gotPath != "/responses" {
		t.Fatalf("upstream saw %s, want native /responses", gotPath)
	}
	if gotBody != body {
		t.Fatalf("request body must be forwarded unconverted:\n got %s\nwant %s", gotBody, body)
	}
	if string(got) != `{"object":"response","id":"resp_native"}` {
		t.Fatalf("native response must pass through unconverted: %s", got)
	}
}

func TestResponsesMode_ConvertDefault(t *testing.T) {
	// Default mode converts: upstream receives chat completions, not /responses.
	var gotPath string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer up.Close()

	s := newTestServer(t, up.URL)
	proxy := httptest.NewServer(s.httpSrv.Handler)
	defer proxy.Close()

	resp, err := http.Post(proxy.URL+"/v1/responses", "application/json",
		strings.NewReader(`{"model":"m","input":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if gotPath != "/chat/completions" {
		t.Fatalf("convert mode must hit /chat/completions, saw %s", gotPath)
	}
}

func TestAPIPrefixStyle(t *testing.T) {
	// Clients configured with provider-native paths (/api/v1/*) must be
	// served identically to /v1/* clients: host swap, nothing else.
	var gotPath string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(`{"object":"list"}`))
	}))
	defer up.Close()

	s := newTestServer(t, up.URL)
	proxy := httptest.NewServer(s.httpSrv.Handler)
	defer proxy.Close()

	for _, p := range []string{"/v1/models", "/api/v1/models"} {
		resp, err := http.Get(proxy.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if gotPath != "/models" {
			t.Fatalf("%s forwarded as %s, want /models", p, gotPath)
		}
	}
}

func TestAPIPrefixStyle_ResponsesConvert(t *testing.T) {
	var gotPath string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer up.Close()

	s := newTestServer(t, up.URL)
	proxy := httptest.NewServer(s.httpSrv.Handler)
	defer proxy.Close()

	resp, err := http.Post(proxy.URL+"/api/v1/responses", "application/json",
		strings.NewReader(`{"model":"m","input":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if gotPath != "/chat/completions" {
		t.Fatalf("/api/v1/responses must convert via /chat/completions, saw %s", gotPath)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// /api/anthropic/* must keep its full path against the upstream HOST
// root — gateways mount the Anthropic protocol beside the base_url path.
func TestPassthrough_AnthropicHostRoot(t *testing.T) {
	var gotPath, gotKey string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotKey = r.URL.Path, r.Header.Get("x-api-key")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"id":"msg_1","content":[]}`))
	}))
	defer up.Close()

	// base_url carries a path component, as real gateways have it.
	cfg := config.Defaults()
	cfg.Upstream.BaseURL = up.URL + "/api/v1"
	s := New(cfg, newTestLogger(), newTestRegistry())
	proxy := httptest.NewServer(s.httpSrv.Handler)
	defer proxy.Close()

	req, _ := http.NewRequest("POST", proxy.URL+"/api/anthropic/v1/messages", strings.NewReader(`{}`))
	req.Header.Set("x-api-key", "sk-ant-test")
	req.Header.Set("anthropic-version", "2023-06-01")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if gotPath != "/api/anthropic/v1/messages" {
		t.Fatalf("upstream path = %q, want /api/anthropic/v1/messages (host-root preserved, not /api/v1/api/anthropic/...)", gotPath)
	}
	if gotKey != "sk-ant-test" {
		t.Fatalf("x-api-key not forwarded verbatim: %q", gotKey)
	}
}

// --- model quirks (passthrough.model_quirks) -------------------------------

// newQuirksTestServer wires the same test config as the other passthrough
// tests, with the quirk rewriter switched on.
func newQuirksTestServer(t *testing.T, upstreamURL string) *Server {
	t.Helper()
	cfg := testConfig(upstreamURL)
	cfg.Passthrough.ModelQuirks = true
	return New(cfg, newTestLogger(), newTestRegistry())
}

// A gpt-6 body from a chat client (grok CLI / opencode shape: max_tokens and
// tools, no reasoning_effort) must reach the upstream in the shape the
// gateway answers 200 to. Measured upstream behavior, 2026-09-30.
func TestPassthrough_ModelQuirksRewriteChatBody(t *testing.T) {
	var gotBody []byte
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"id":"c1","choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer up.Close()

	s := newQuirksTestServer(t, up.URL)
	proxy := httptest.NewServer(s.httpSrv.Handler)
	defer proxy.Close()

	body := `{"model":"gpt-6-luna","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"read_file"}}],"max_tokens":32000,"stream":false}`
	resp, err := http.Post(proxy.URL+"/api/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	var doc map[string]json.RawMessage
	if err := json.Unmarshal(gotBody, &doc); err != nil {
		t.Fatalf("upstream body is not JSON: %v\n%s", err, gotBody)
	}
	if string(doc["max_completion_tokens"]) != "32000" {
		t.Fatalf("upstream must see max_completion_tokens, got %s", gotBody)
	}
	if string(doc["reasoning_effort"]) != `"none"` {
		t.Fatalf("upstream must see reasoning_effort=none, got %s", gotBody)
	}
	if _, ok := doc["max_tokens"]; ok {
		t.Fatalf("max_tokens must not reach the upstream, got %s", gotBody)
	}
	if s.metrics.PassthroughRewritesTotal == nil {
		t.Fatal("rewrite counter missing")
	}
}

// The Anthropic mount keeps its host-root path and gets the rename plus the
// thinking drop.
func TestPassthrough_ModelQuirksRewriteAnthropicBody(t *testing.T) {
	var gotPath string
	var gotBody []byte
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotBody, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message"}`))
	}))
	defer up.Close()

	s := newQuirksTestServer(t, up.URL)
	proxy := httptest.NewServer(s.httpSrv.Handler)
	defer proxy.Close()

	body := `{"model":"gpt-6-luna","max_tokens":1024,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`
	resp, err := http.Post(proxy.URL+"/api/anthropic/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if gotPath != "/api/anthropic/v1/messages" {
		t.Fatalf("anthropic mount must keep its path, upstream saw %s", gotPath)
	}

	var doc map[string]json.RawMessage
	if err := json.Unmarshal(gotBody, &doc); err != nil {
		t.Fatalf("upstream body is not JSON: %v\n%s", err, gotBody)
	}
	if string(doc["max_completion_tokens"]) != "1024" {
		t.Fatalf("max_tokens must be renamed on the anthropic mount, got %s", gotBody)
	}
	if _, ok := doc["thinking"]; ok {
		t.Fatalf("thinking must not reach the upstream, got %s", gotBody)
	}
}

// With the feature off (the default) the route stays byte-for-byte.
func TestPassthrough_ModelQuirksOffIsByteExact(t *testing.T) {
	var gotBody string
	proxy, _ := newPassthroughTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		_, _ = w.Write([]byte("ok"))
	}))

	body := `{"model":"gpt-6-luna","messages":[],"tools":[{"type":"function","function":{"name":"f"}}],"max_tokens":5}`
	resp, err := http.Post(proxy.URL+"/api/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if gotBody != body {
		t.Fatalf("quirks off must not touch the body:\n got %s\nwant %s", gotBody, body)
	}
}

// Models outside the family keep their bytes even with the rewriter on.
func TestPassthrough_ModelQuirksOtherModelsUntouched(t *testing.T) {
	var gotBody string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		_, _ = w.Write([]byte("ok"))
	}))
	defer up.Close()

	s := newQuirksTestServer(t, up.URL)
	proxy := httptest.NewServer(s.httpSrv.Handler)
	defer proxy.Close()

	body := `{"model":"glm-5.3","messages":[],"max_tokens":32,"temperature":0.7}`
	resp, err := http.Post(proxy.URL+"/api/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if gotBody != body {
		t.Fatalf("other models must pass through unrewritten:\n got %s\nwant %s", gotBody, body)
	}
}

// Bodies above passthrough.max_rewrite_bytes stream through unrewritten: the
// rewriter must not silently buffer arbitrarily large requests.
func TestPassthrough_ModelQuirksLargeBodyStreamsUnrewritten(t *testing.T) {
	var gotBody string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		_, _ = w.Write([]byte("ok"))
	}))
	defer up.Close()

	cfg := testConfig(up.URL)
	cfg.Passthrough.ModelQuirks = true
	cfg.Passthrough.MaxRewriteBytes = 1024
	s := New(cfg, newTestLogger(), newTestRegistry())
	proxy := httptest.NewServer(s.httpSrv.Handler)
	defer proxy.Close()

	body := `{"model":"gpt-6-luna","messages":[{"role":"user","content":"` + strings.Repeat("x", 2048) + `"}],"max_tokens":5}`
	resp, err := http.Post(proxy.URL+"/api/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if gotBody != body {
		t.Fatal("a body above max_rewrite_bytes must stream through unchanged")
	}
}

// newTestServerWithConfig 与 newTestServer 相同,但用调用方给的配置(健康/回退等用例需要)。
func newTestServerWithConfig(t *testing.T, upstreamURL string, cfg config.Config) *Server {
	t.Helper()
	cfg.Upstream.BaseURL = upstreamURL
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(cfg, logger, metrics.NewRegistry())
}
