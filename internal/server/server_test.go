package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dncore/synapse-protocol-adapter/internal/completions"
	"github.com/dncore/synapse-protocol-adapter/internal/config"
	"github.com/dncore/synapse-protocol-adapter/internal/metrics"
	"github.com/dncore/synapse-protocol-adapter/internal/responses"
)

func testConfig(upstreamURL string) config.Config {
	cfg := config.Defaults()
	cfg.Upstream.BaseURL = upstreamURL
	cfg.Limits.MaxConcurrency = 200
	// Same 429-absorption semantics as production, but with test-scale
	// timings so a retry sequence costs milliseconds, not half a minute.
	cfg.UpstreamRetry.InitialBackoff = time.Millisecond
	cfg.UpstreamRetry.MaxBackoff = 4 * time.Millisecond
	cfg.UpstreamRetry.Budget = 2 * time.Second
	return cfg
}

// A client that declares a body and then stops mid-way must not pin the
// handler forever: the server sets no ReadTimeout (streaming responses are
// long-lived), so timeouts.body_read is the only bound. This is the failure
// that took the deployed proxy down — a dozen stalled uploads held every
// concurrency slot and every later request queued for 60s and then got 429.
func TestBodyRead_StalledUploadIsBounded(t *testing.T) {
	cfg := testConfig("http://127.0.0.1:1/")
	cfg.Timeouts.BodyRead = 150 * time.Millisecond
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), metrics.NewRegistry())
	srv := httptest.NewServer(s.httpSrv.Handler)
	defer srv.Close()

	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Declare 1000 bytes of body, send a few, then stop talking.
	if _, err := io.WriteString(conn, "POST /v1/responses HTTP/1.1\r\n"+
		"Host: t\r\nContent-Type: application/json\r\nContent-Length: 1000\r\n\r\n"+`{"model":`); err != nil {
		t.Fatal(err)
	}

	// First wait for the handler to take the request up — only then does a
	// still-nonzero gauge mean the stalled body is pinning it.
	waitFor(t, 2*time.Second, func() bool { return s.metrics.ActiveRequests.Value() == 1 },
		"handler never started serving the stalled upload")

	// The handler must let go of the request on its own; until it does, the
	// stalled upload is holding a connection, the buffer and a handler slot.
	waitFor(t, 5*time.Second, func() bool { return s.metrics.ActiveRequests.Value() == 0 },
		"stalled upload is still held after timeouts.body_read")
}

// The converted route keeps its 413 contract: a body over the limit is
// rejected with the same JSON, the body_too_large counter is the one that
// moves, and the upstream is never called. Only the *trigger* changed in this
// change (0 now being "unlimited"); the answer did not.
func TestResponses_BodyOverLimitStill413(t *testing.T) {
	var upstreamCalls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(200)
	}))
	t.Cleanup(up.Close)

	cfg := testConfig(up.URL)
	cfg.Limits.MaxBodyBytes = 1024
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), metrics.NewRegistry())
	proxy := httptest.NewServer(s.httpSrv.Handler)
	t.Cleanup(proxy.Close)

	body := `{"model":"m","input":"` + strings.Repeat("a", 2048) + `"}`
	resp, err := http.Post(proxy.URL+"/v1/responses", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", resp.StatusCode)
	}
	want := `{"error":{"code":"413","message":"request body exceeds proxy limit","type":"invalid_request_error"}}`
	if strings.TrimSpace(string(got)) != want {
		t.Fatalf("413 body changed:\n got %s\nwant %s", got, want)
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("upstream was called %d times for a rejected body", upstreamCalls.Load())
	}

	m, err := http.Get(proxy.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	metricsText, _ := io.ReadAll(m.Body)
	m.Body.Close()
	if !strings.Contains(string(metricsText), `protocol_proxy_errors_total{type="body_too_large"} 1`) {
		t.Fatalf("body_too_large counter missing:\n%s", metricsText)
	}
}

// max_body_bytes: 0 (the default) means the converting route stops 413ing:
// the body is decoded whatever its size, and the request reaches the upstream.
// What that costs per request is the operator's trade-off (see
// config.Limits.MaxBodyBytes) — this pins the behavior, not a bound.
func TestResponses_UnlimitedBodyAccepted(t *testing.T) {
	up := &fakeUpstream{}
	upSrv := httptest.NewServer(up)
	t.Cleanup(upSrv.Close)

	cfg := testConfig(upSrv.URL)
	cfg.Limits.MaxBodyBytes = 0
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), metrics.NewRegistry())
	proxy := httptest.NewServer(s.httpSrv.Handler)
	t.Cleanup(proxy.Close)

	body := `{"model":"m","input":"` + strings.Repeat("a", 1<<20) + `"}`
	resp, err := http.Post(proxy.URL+"/v1/responses", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		got, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, got)
	}

	up.mu.Lock()
	forwarded := len(up.lastBody)
	up.mu.Unlock()
	if forwarded == 0 {
		t.Fatal("converted body never reached the upstream")
	}
}

func waitFor(t *testing.T, within time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal(msg)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func newTestServer(t *testing.T, upstreamURL string) *Server {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(testConfig(upstreamURL), logger, metrics.NewRegistry())
}

// fakeUpstream is a chat completions provider recording the last request
// and able to serve non-streamed, streamed, and error responses.
type fakeUpstream struct {
	mu          sync.Mutex
	lastAuth    string
	lastHeaders http.Header
	lastBody    []byte

	stream  bool
	handler func(w http.ResponseWriter, r *http.Request) // optional override
}

func (f *fakeUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.lastAuth = r.Header.Get("Authorization")
	f.lastHeaders = r.Header.Clone()
	body, _ := io.ReadAll(r.Body)
	f.lastBody = body
	override := f.handler
	stream := f.stream
	f.mu.Unlock()

	if override != nil {
		override(w, r)
		return
	}

	var req struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(body, &req)

	if !stream && !req.Stream {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		fmt.Fprint(w, `{"id":"chatcmpl-1","object":"chat.completion","created":1700000000,"model":"test",`+
			`"choices":[{"index":0,"message":{"role":"assistant","content":"hello world"},"finish_reason":"stop"}],`+
			`"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(200)
	fl, _ := w.(http.Flusher)
	flush := func() {
		if fl != nil {
			fl.Flush()
		}
	}
	fmt.Fprint(w, "data: {\"id\":\"chatcmpl-2\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"test\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"he\"}}]}\n\n")
	flush()
	fmt.Fprint(w, "data: {\"id\":\"chatcmpl-2\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"test\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"llo\"}}]}\n\n")
	flush()
	fmt.Fprint(w, "data: {\"id\":\"chatcmpl-2\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"test\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
	flush()
	fmt.Fprint(w, "data: {\"id\":\"chatcmpl-2\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"test\",\"choices\":[],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":3,\"total_tokens\":12}}\n\n")
	flush()
	fmt.Fprint(w, "data: [DONE]\n\n")
	flush()
}

func responsesBody(stream bool) string {
	s := "false"
	if stream {
		s = "true"
	}
	return `{"model":"test","input":"hi","stream":` + s + `}`
}

func TestProxy_NonStreaming(t *testing.T) {
	up := &fakeUpstream{}
	upSrv := httptest.NewServer(up)
	defer upSrv.Close()

	s := newTestServer(t, upSrv.URL)
	proxySrv := httptest.NewServer(s.httpSrv.Handler)
	defer proxySrv.Close()

	req, _ := http.NewRequest("POST", proxySrv.URL+"/v1/responses", strings.NewReader(responsesBody(false)))
	req.Header.Set("Authorization", "Bearer client-secret-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	var out responses.Response
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Object != "response" || out.Status != "completed" {
		t.Fatalf("bad response envelope: %+v", out)
	}
	if len(out.Output) != 1 || out.Output[0].Content.Parts[0].Text != "hello world" {
		t.Fatalf("bad output: %+v", out.Output)
	}
	if out.Usage == nil || out.Usage.InputTokens != 10 || out.Usage.OutputTokens != 5 {
		t.Fatalf("bad usage: %+v", out.Usage)
	}

	// Authorization must pass through verbatim.
	up.mu.Lock()
	auth := up.lastAuth
	up.mu.Unlock()
	if auth != "Bearer client-secret-token" {
		t.Fatalf("Authorization not forwarded verbatim: %q", auth)
	}
}

func TestProxy_Streaming(t *testing.T) {
	up := &fakeUpstream{stream: true}
	upSrv := httptest.NewServer(up)
	defer upSrv.Close()

	s := newTestServer(t, upSrv.URL)
	proxySrv := httptest.NewServer(s.httpSrv.Handler)
	defer proxySrv.Close()

	req, _ := http.NewRequest("POST", proxySrv.URL+"/v1/responses", strings.NewReader(responsesBody(true)))
	req.Header.Set("Authorization", "Bearer xyz")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content type: %s", ct)
	}

	var events []responses.Event
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 16<<20)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		if payload == "[DONE]" {
			continue
		}
		var ev responses.Event
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			t.Fatalf("bad event JSON %q: %v", payload, err)
		}
		events = append(events, ev)
	}
	if len(events) == 0 {
		t.Fatal("no events")
	}
	if events[0].Type != "response.created" {
		t.Fatalf("first event: %s", events[0].Type)
	}
	var text strings.Builder
	completed := false
	for _, ev := range events {
		switch ev.Type {
		case "response.output_text.delta":
			text.WriteString(ev.Delta)
		case "response.completed":
			completed = true
			if ev.Response == nil || ev.Response.Usage == nil || ev.Response.Usage.InputTokens != 9 {
				t.Fatalf("completed event usage wrong: %+v", ev.Response.Usage)
			}
		}
	}
	if text.String() != "hello" {
		t.Fatalf("streamed text wrong: %q", text.String())
	}
	if !completed {
		t.Fatal("missing response.completed")
	}
}

func TestProxy_ToolCallsRoundTrip(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,`+
			`"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_9","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"SF\"}"}}]},`+
			`"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`)
	}))
	defer up.Close()

	s := newTestServer(t, up.URL)
	proxySrv := httptest.NewServer(s.httpSrv.Handler)
	defer proxySrv.Close()

	body := `{"model":"m","input":"weather?","tools":[{"type":"function","name":"get_weather","parameters":{"type":"object"}}]}`
	resp, err := http.Post(proxySrv.URL+"/v1/responses", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out responses.Response
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if len(out.Output) != 1 || out.Output[0].Type != "function_call" || out.Output[0].CallID != "call_9" ||
		out.Output[0].Name != "get_weather" || *out.Output[0].Arguments != `{"city":"SF"}` {
		t.Fatalf("tool call round trip broken: %+v", out.Output)
	}
}

func TestProxy_HeaderPassthroughMatrix(t *testing.T) {
	var got http.Header
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		fmt.Fprint(w, `{"id":"c","model":"m","choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer up.Close()

	s := newTestServer(t, up.URL)
	proxySrv := httptest.NewServer(s.httpSrv.Handler)
	defer proxySrv.Close()

	req, _ := http.NewRequest("POST", proxySrv.URL+"/v1/responses", strings.NewReader(responsesBody(false)))
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("OpenAI-Beta", "responses=v1")
	req.Header.Set("X-Session-Id", "sess-42")
	req.Header.Set("X-Custom-Thing", "custom-value")
	req.Header.Set("Connection", "keep-alive")
	req.Header.Set("Accept-Encoding", "gzip, br")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if got.Get("Authorization") != "Bearer tok" {
		t.Fatalf("Authorization lost")
	}
	if got.Get("OpenAI-Beta") != "responses=v1" {
		t.Fatalf("OpenAI-* lost")
	}
	if got.Get("X-Session-Id") != "sess-42" || got.Get("X-Custom-Thing") != "custom-value" {
		t.Fatalf("X-* lost: %v", got)
	}
	// The client's own Accept-Encoding must not be forwarded (we must parse
	// the body); Go's transport may negotiate plain gzip itself, which it
	// transparently decompresses. "gzip, br" verbatim would break that.
	if ae := got.Get("Accept-Encoding"); strings.Contains(ae, "br") || ae == "gzip, br" {
		t.Fatalf("client Accept-Encoding leaked through: %q", ae)
	}
}

func TestProxy_ClientDisconnectCancelsUpstream(t *testing.T) {
	var upstreamCanceled atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		// Hold the stream open until the upstream request is canceled.
		<-r.Context().Done()
		upstreamCanceled.Add(1)
	}))
	defer up.Close()

	s := newTestServer(t, up.URL)
	proxySrv := httptest.NewServer(s.httpSrv.Handler)
	defer proxySrv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", proxySrv.URL+"/v1/responses", strings.NewReader(responsesBody(true)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	// Headers received; now the client vanishes.
	resp.Body.Close()
	cancel()

	deadline := time.Now().Add(5 * time.Second)
	for upstreamCanceled.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if upstreamCanceled.Load() == 0 {
		t.Fatal("upstream request was not canceled after client disconnect")
	}
}

func TestProxy_UpstreamErrorForwarded(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(429)
		fmt.Fprint(w, `{"error":{"message":"rate limited","type":"rate_limit_error","code":"429"}}`)
	}))
	defer up.Close()

	s := newTestServer(t, up.URL)
	proxySrv := httptest.NewServer(s.httpSrv.Handler)
	defer proxySrv.Close()

	resp, err := http.Post(proxySrv.URL+"/v1/responses", "application/json", strings.NewReader(responsesBody(false)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 429 {
		t.Fatalf("status must be preserved, got %d", resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	emsg := out["error"].(map[string]any)["message"]
	if emsg != "rate limited" {
		t.Fatalf("error message not relayed: %v", out)
	}
}

func TestProxy_BadRequests(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream must not be called")
	}))
	defer up.Close()

	s := newTestServer(t, up.URL)
	proxySrv := httptest.NewServer(s.httpSrv.Handler)
	defer proxySrv.Close()

	cases := []struct {
		name   string
		body   string
		status int
	}{
		{"malformed json", `{not json`, 400},
		{"previous_response_id", `{"model":"m","input":"x","previous_response_id":"resp_1"}`, 400},
		{"unsupported item", `{"model":"m","input":[{"type":"computer_call"}]}`, 400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := http.Post(proxySrv.URL+"/v1/responses", "application/json", strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("status %d want %d", resp.StatusCode, tc.status)
			}
		})
	}
}

func TestProxy_Concurrency(t *testing.T) {
	up := &fakeUpstream{}
	upSrv := httptest.NewServer(up)
	defer upSrv.Close()

	s := newTestServer(t, upSrv.URL)
	proxySrv := httptest.NewServer(s.httpSrv.Handler)
	defer proxySrv.Close()

	for _, n := range []int{10, 50, 100, 200} {
		t.Run(fmt.Sprintf("%d-concurrent", n), func(t *testing.T) {
			var wg sync.WaitGroup
			errs := make(chan error, n)
			for i := 0; i < n; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					resp, err := http.Post(proxySrv.URL+"/v1/responses", "application/json", strings.NewReader(responsesBody(false)))
					if err != nil {
						errs <- err
						return
					}
					defer resp.Body.Close()
					if resp.StatusCode != 200 {
						errs <- fmt.Errorf("status %d", resp.StatusCode)
						return
					}
					var out responses.Response
					if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
						errs <- err
						return
					}
					if out.Output[0].Content.Parts[0].Text != "hello world" {
						errs <- fmt.Errorf("wrong text")
					}
				}()
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				t.Error(err)
			}
		})
	}
}

// Unlimited mode (max_concurrency: 0): no semaphore, no queueing — all
// requests go straight through regardless of count.
func TestProxy_UnlimitedConcurrency(t *testing.T) {
	up := &fakeUpstream{}
	upSrv := httptest.NewServer(up)
	defer upSrv.Close()

	cfg := testConfig(upSrv.URL)
	cfg.Limits.MaxConcurrency = 0
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := New(cfg, logger, metrics.NewRegistry())
	proxySrv := httptest.NewServer(s.httpSrv.Handler)
	defer proxySrv.Close()

	const n = 64
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Post(proxySrv.URL+"/v1/responses", "application/json", strings.NewReader(responsesBody(false)))
			if err != nil {
				errs <- err
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != 200 {
				errs <- fmt.Errorf("status %d", resp.StatusCode)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// In-band rejection carried by the stream's opening frame: the gateway
// answers HTTP 200 but streams {"error":{...}} first. Nothing has reached the
// client yet, so the rejection is answerable with a status code — an in-stream
// error event is invisible to clients that only look at the HTTP status and
// the terminal event (Codex CLI ignores `event: error` and discards the turn).
func TestProxy_StreamInBandError(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprint(w, "data: {\"error\":{\"message\":\"Model access denied\",\"type\":\"forbidden\",\"model\":\"x\"}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer up.Close()

	s := newTestServer(t, up.URL)
	proxySrv := httptest.NewServer(s.httpSrv.Handler)
	defer proxySrv.Close()

	resp, err := http.Post(proxySrv.URL+"/v1/responses", "application/json", strings.NewReader(responsesBody(true)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 for a forbidden in-band error", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); strings.Contains(ct, "event-stream") {
		t.Fatalf("rejection answered as a stream, want an error body (Content-Type %q)", ct)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "Model access denied") {
		t.Fatalf("upstream message lost:\n%s", body)
	}
}

// The gateway presents a provider-side validation refusal the same way: 200 +
// first frame "Provider returned 422" with http_status 422 (measured
// 2026-12-22: a deepseek content part missing `text`). It is a property of the
// request body, so it is relayed as a non-retriable 400 rather than the
// default 502 that made clients retry the identical body five times.
func TestProxy_StreamInBandProviderValidation(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprint(w, "data: {\"error\":{\"message\":\"Provider returned 422\",\"type\":\"api_error\",\"http_status\":422}}\n\n")
	}))
	defer up.Close()

	s := newTestServer(t, up.URL)
	proxySrv := httptest.NewServer(s.httpSrv.Handler)
	defer proxySrv.Close()

	resp, err := http.Post(proxySrv.URL+"/v1/responses", "application/json", strings.NewReader(responsesBody(true)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for a provider validation refusal", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "Provider returned 422") {
		t.Fatalf("upstream message lost:\n%s", body)
	}
}

// The gateway's streamed 422 frame drops the provider's explanation, but the
// same request sent without streaming gets it in the HTTP 422 body. The
// proxy replays once to recover that text and relays it as the 400 message
// (measured 2026-12-25: provider deserializer "missing field `arguments`").
func TestProxy_StreamInBandProviderValidationRelaysDetail(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Stream bool `json:"stream"`
		}
		_ = json.Unmarshal(body, &req)
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			fmt.Fprint(w, "data: {\"error\":{\"message\":\"Provider returned 422\",\"type\":\"api_error\",\"http_status\":422}}\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprint(w, `{"detail":{"message":"Failed to deserialize the JSON body into the target type: messages[2]: missing field ` + "`arguments`" + `","type":"invalid_request_error","code":"invalid_request_error"}}`)
	}))
	defer up.Close()

	s := newTestServer(t, up.URL)
	proxySrv := httptest.NewServer(s.httpSrv.Handler)
	defer proxySrv.Close()

	resp, err := http.Post(proxySrv.URL+"/v1/responses", "application/json", strings.NewReader(responsesBody(true)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for a provider validation refusal", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "missing field `arguments`") {
		t.Fatalf("provider detail was not relayed:\n%s", body)
	}
	if calls.Load() < 2 {
		t.Fatalf("expected a non-streaming replay to recover the detail, upstream got %d call(s)", calls.Load())
	}
}

// If the non-streaming replay is accepted after the streamed 422 frame, the
// completion is served as a synthesized stream instead of failing a turn the
// provider actually accepted.
func TestProxy_StreamInBandProviderValidationRecoversCompletion(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Stream bool `json:"stream"`
		}
		_ = json.Unmarshal(body, &req)
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			fmt.Fprint(w, "data: {\"error\":{\"message\":\"Provider returned 422\",\"type\":\"api_error\",\"http_status\":422}}\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		fmt.Fprint(w, `{"id":"chatcmpl-9","object":"chat.completion","created":1700000000,"model":"test",`+
			`"choices":[{"index":0,"message":{"role":"assistant","content":"recovered answer"},"finish_reason":"stop"}],`+
			`"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
	}))
	defer up.Close()

	s := newTestServer(t, up.URL)
	proxySrv := httptest.NewServer(s.httpSrv.Handler)
	defer proxySrv.Close()

	resp, err := http.Post(proxySrv.URL+"/v1/responses", "application/json", strings.NewReader(responsesBody(true)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 after a successful replay", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	text := string(body)
	if !strings.Contains(text, "recovered answer") {
		t.Fatalf("recovered completion missing from stream:\n%s", text)
	}
	if !strings.Contains(text, "event: response.completed") {
		t.Fatalf("recovered stream not completed:\n%s", text)
	}
}

// A non-streaming upstream 422 carries the provider's explanation inside the
// FastAPI {"detail":{"message":...}} envelope; the relay must surface that
// text itself, not the raw JSON blob (measured 2026-12-25).
func TestProxy_NonStreamUpstreamValidationRelaysDetail(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprint(w, `{"detail":{"message":"Failed to deserialize: missing field ` + "`arguments`" + `","type":"invalid_request_error","code":"invalid_request_error"}}`)
	}))
	defer up.Close()

	s := newTestServer(t, up.URL)
	proxySrv := httptest.NewServer(s.httpSrv.Handler)
	defer proxySrv.Close()

	resp, err := http.Post(proxySrv.URL+"/v1/responses", "application/json", strings.NewReader(responsesBody(false)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want the upstream 422 preserved", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `"message":"Failed to deserialize: missing field ` + "`arguments`" + `"`) {
		t.Fatalf("provider detail was not relayed cleanly:\n%s", body)
	}
}

func TestUpstreamErrorDetails_FastAPIEnvelopes(t *testing.T) {
	cases := []struct {
		name, body, wantMsg, wantType, wantCode string
	}{
		{
			"nested detail object",
			"{\"detail\":{\"message\":\"missing field `arguments`\",\"type\":\"invalid_request_error\",\"code\":\"invalid_request_error\"}}",
			"missing field `arguments`", "invalid_request_error", "invalid_request_error",
		},
		{"detail string", `{"detail":"too many"}`, "too many", "upstream_error", "422"},
		{"openai envelope", `{"error":{"message":"nope","type":"api_error","code":"x"}}`, "nope", "api_error", "x"},
		{"raw text", "plain failure", "plain failure", "upstream_error", "422"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg, typ, code := upstreamErrorDetails(mkResp(422, "", tc.body))
			if msg != tc.wantMsg || typ != tc.wantType || code != tc.wantCode {
				t.Fatalf("got (%q, %q, %q), want (%q, %q, %q)", msg, typ, code, tc.wantMsg, tc.wantType, tc.wantCode)
			}
		})
	}
}

// A rejection arriving after output has already been streamed cannot change
// the status, so it keeps the error event AND closes the turn properly: the
// client keeps what it received instead of losing the whole turn.
func TestProxy_StreamInBandErrorAfterOutputCompletes(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"partial answer\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"error\":{\"message\":\"channel went away\",\"type\":\"api_error\"}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer up.Close()

	s := newTestServer(t, up.URL)
	proxySrv := httptest.NewServer(s.httpSrv.Handler)
	defer proxySrv.Close()

	resp, err := http.Post(proxySrv.URL+"/v1/responses", "application/json", strings.NewReader(responsesBody(true)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	text := string(body)
	if !strings.Contains(text, "channel went away") {
		t.Fatalf("error event missing:\n%s", text)
	}
	if !strings.Contains(text, "event: response.completed") {
		t.Fatalf("turn with produced output must be closed with response.completed:\n%s", text)
	}
	if !strings.Contains(text, "partial answer") {
		t.Fatalf("already-produced output was dropped:\n%s", text)
	}
}

// The counterpart: a rejection that arrives before any output must NOT produce
// a completion, because that would tell the client the model answered when it
// did not. The opening frame here is a role delta, so the peek passes it
// through and the error lands mid-stream.
func TestProxy_StreamInBandErrorWithoutOutputDoesNotComplete(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"error\":{\"message\":\"channel went away\",\"type\":\"api_error\"}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer up.Close()

	s := newTestServer(t, up.URL)
	proxySrv := httptest.NewServer(s.httpSrv.Handler)
	defer proxySrv.Close()

	resp, err := http.Post(proxySrv.URL+"/v1/responses", "application/json", strings.NewReader(responsesBody(true)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	text := string(body)
	if !strings.Contains(text, "channel went away") {
		t.Fatalf("error event missing:\n%s", text)
	}
	if strings.Contains(text, "response.completed") {
		t.Fatalf("must not complete a turn that produced no output:\n%s", text)
	}
}

// A stream that opens but never sends a frame must not hold the client's
// response headers open indefinitely: the peek gives up and the stream
// proceeds as before, leaving the client's own timeouts in charge.
func TestProxy_StalledStreamStillGetsHeaders(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer up.Close()
	defer close(release)

	s := newTestServer(t, up.URL)
	proxySrv := httptest.NewServer(s.httpSrv.Handler)
	defer proxySrv.Close()

	start := time.Now()
	resp, err := http.Post(proxySrv.URL+"/v1/responses", "application/json", strings.NewReader(responsesBody(true)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if elapsed := time.Since(start); elapsed > 3*peekFirstFrameTimeout {
		t.Fatalf("headers took %s; the peek bound was not applied", elapsed)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "event-stream") {
		t.Fatalf("Content-Type = %q, want an SSE stream", ct)
	}
}

func TestInBandRejectionStatus(t *testing.T) {
	cases := []struct {
		name string
		err  completions.ErrorBody
		want int
	}{
		{"forbidden type", completions.ErrorBody{Type: "forbidden", Message: "nope"}, http.StatusForbidden},
		{"permission wording", completions.ErrorBody{Type: "api_error", Message: "permission denied"}, http.StatusForbidden},
		{"rate limit", completions.ErrorBody{Type: "api_error", Message: "Too many requests in recent 10 seconds. Maximum allowed: 20"}, http.StatusTooManyRequests},
		{"quota", completions.ErrorBody{Type: "api_error", Message: "quota exhausted"}, http.StatusTooManyRequests},
		// The gateway's real spent-budget frame carries BOTH signals (measured
		// 2026-10-15): type=forbidden plus quota wording. Quota must win, or a
		// monthly budget that resets reads to clients as a permanent refusal.
		{"quota framed as forbidden", completions.ErrorBody{Type: "forbidden", Message: "Monthly quota exceeded", Code: "forbidden"}, http.StatusTooManyRequests},
		// A bare "limit" must not become a retriable 429: this one is fatal.
		{"context limit stays an upstream error", completions.ErrorBody{Type: "api_error", Message: "context length limit exceeded"}, http.StatusBadGateway},
		{"generic", completions.ErrorBody{Type: "api_error", Message: "Provider returned 400"}, http.StatusBadGateway},
		// Provider-side request validation refusal (measured 2026-12-22): a
		// deterministic bad body, not a channel problem — 400, not a retriable
		// 502. The frame carries the provider status as http_status.
		{"provider validation 422", completions.ErrorBody{Type: "api_error", Message: "Provider returned 422", HTTPStatus: 422}, http.StatusBadRequest},
		{"provider validation 422 without http_status", completions.ErrorBody{Type: "api_error", Message: "Provider returned 422"}, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := inBandRejectionStatus(&tc.err); got != tc.want {
				t.Fatalf("status = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestOperationalEndpoints(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer up.Close()

	s := newTestServer(t, up.URL)
	proxySrv := httptest.NewServer(s.httpSrv.Handler)
	defer proxySrv.Close()

	// /health
	resp, _ := http.Get(proxySrv.URL + "/health")
	if resp.StatusCode != 200 {
		t.Fatalf("/health = %d", resp.StatusCode)
	}
	resp.Body.Close()

	// /ready
	resp, _ = http.Get(proxySrv.URL + "/ready")
	if resp.StatusCode != 200 {
		t.Fatalf("/ready = %d", resp.StatusCode)
	}
	resp.Body.Close()

	// /metrics
	resp, _ = http.Get(proxySrv.URL + "/metrics")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	text := string(body)
	for _, want := range []string{
		"protocol_proxy_requests_total",
		"protocol_proxy_request_duration_seconds",
		"protocol_proxy_first_byte_latency_seconds",
		"protocol_proxy_active_requests",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("/metrics missing %s", want)
		}
	}
}

func TestShutdown_ReadyFlipsTo503(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer up.Close()

	s := newTestServer(t, up.URL)
	proxySrv := httptest.NewServer(s.httpSrv.Handler)
	defer proxySrv.Close()

	resp, _ := http.Get(proxySrv.URL + "/ready")
	if resp.StatusCode != 200 {
		t.Fatalf("ready before shutdown = %d", resp.StatusCode)
	}
	resp.Body.Close()

	go func() { _ = s.Shutdown() }()

	deadline := time.Now().Add(2 * time.Second)
	for {
		resp, err := http.Get(proxySrv.URL + "/ready")
		if err == nil {
			code := resp.StatusCode
			resp.Body.Close()
			if code == 503 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("/ready never flipped to 503")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// --- per-user concurrency queueing ---

// gatingUpstream holds every request until the test releases it, so
// concurrency limits are observable.
type gatingUpstream struct {
	mu       sync.Mutex
	inFlight int
	peak     int
	release  chan struct{}
}

func newGatingUpstream() *gatingUpstream {
	return &gatingUpstream{release: make(chan struct{})}
}

func (g *gatingUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	g.inFlight++
	if g.inFlight > g.peak {
		g.peak = g.inFlight
	}
	g.mu.Unlock()

	<-g.release

	g.mu.Lock()
	g.inFlight--
	g.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{"id":"chatcmpl-1","object":"chat.completion","created":1700000000,"model":"test",`+
		`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],`+
		`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
}

func (g *gatingUpstream) snapshot() (inFlight, peak int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.inFlight, g.peak
}

// pulse lets one held upstream request complete.
func (g *gatingUpstream) pulse() { g.release <- struct{}{} }

func (g *gatingUpstream) waitForInFlight(t *testing.T, n int) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		if in, _ := g.snapshot(); in == n {
			return
		}
		select {
		case <-deadline:
			in, peak := g.snapshot()
			t.Fatalf("upstream in-flight never reached %d (now %d, peak %d)", n, in, peak)
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
}

