package keyd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testMgmtKey = "test-management-key"
	testModel   = "test-model"
	testExpiry  = "2099-01-01T00:00:00Z"
)

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type recordedRequest struct {
	Header http.Header
	Body   map[string]any
}

// upstreamBehavior holds the fake upstream's knobs.
type upstreamBehavior struct {
	status           int    // non-zero: reply with this status and errBody
	errBody          string // body for status replies
	content          string // completion text
	promptTokens     int64
	completionTokens int64 // -1: report the forwarded max_tokens
	noUsage          bool
	delay            time.Duration // pause between stream chunks
	gate             chan struct{} // stream: wait for close before the last chunks
	hang             bool          // send nothing and wait for the client to leave
	hangAfterFirst   bool          // stream: send one chunk then wait for the client to leave
	hangAfterUsage   bool          // stream: send the usage chunk then wait for the client to leave
}

// fakeUpstream is an OpenAI-compatible chat server for tests.
type fakeUpstream struct {
	srv *httptest.Server

	mu       sync.Mutex
	requests []recordedRequest
	b        upstreamBehavior
}

func newFakeUpstream(t *testing.T) *fakeUpstream {
	f := &fakeUpstream{b: upstreamBehavior{content: "hello", promptTokens: 10, completionTokens: 5}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeUpstream) URL() string { return f.srv.URL + "/v1" }

// set changes the behaviour for subsequent requests.
func (f *fakeUpstream) set(fn func(*upstreamBehavior)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(&f.b)
}

func (f *fakeUpstream) recorded() []recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedRequest(nil), f.requests...)
}

func (f *fakeUpstream) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/chat/completions" || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	var body map[string]any
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	_ = dec.Decode(&body)
	f.mu.Lock()
	f.requests = append(f.requests, recordedRequest{Header: r.Header.Clone(), Body: body})
	b := f.b
	f.mu.Unlock()
	if b.hang {
		<-r.Context().Done()
		return
	}
	if b.status != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(b.status)
		io.WriteString(w, b.errBody)
		return
	}
	completion := b.completionTokens
	if completion < 0 {
		completion, _ = body["max_tokens"].(json.Number).Int64()
	}
	usage := map[string]any{"prompt_tokens": b.promptTokens, "completion_tokens": completion, "total_tokens": b.promptTokens + completion}
	if stream, _ := body["stream"].(bool); stream {
		serveStream(w, r, b, body, usage)
		return
	}
	resp := map[string]any{
		"id": "cmpl-1", "object": "chat.completion", "model": body["model"],
		"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": b.content}, "finish_reason": "stop"}},
	}
	if !b.noUsage {
		resp["usage"] = usage
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func serveStream(w http.ResponseWriter, r *http.Request, b upstreamBehavior, body map[string]any, usage map[string]any) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	chunk := func(v map[string]any) {
		data, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", data)
		rc.Flush()
	}
	delta := func(s string) map[string]any {
		return map[string]any{"id": "c", "object": "chat.completion.chunk", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": s}}}}
	}
	chunk(delta(b.content))
	if b.hangAfterFirst {
		<-r.Context().Done()
		return
	}
	if b.gate != nil {
		select {
		case <-b.gate:
		case <-r.Context().Done():
			return
		}
	}
	if b.delay > 0 {
		time.Sleep(b.delay)
	}
	chunk(delta(" world"))
	opts, _ := body["stream_options"].(map[string]any)
	if inc, _ := opts["include_usage"].(bool); inc && !b.noUsage {
		chunk(map[string]any{"id": "c", "object": "chat.completion.chunk", "choices": []any{}, "usage": usage})
	}
	if b.hangAfterUsage {
		<-r.Context().Done()
		return
	}
	io.WriteString(w, "data: [DONE]\n\n")
	rc.Flush()
}

// harness is an in-process keyd with a fake upstream.
type harness struct {
	t     *testing.T
	up    *fakeUpstream
	cfg   *Config
	store *Store
	srv   *Server
	ts    *httptest.Server
	logs  *syncBuffer
	skew  atomic.Int64 // added to time.Now for keyd's clock
}

func testConfig(upstream, stateDir string) *Config {
	cfg := &Config{
		StateDir:         stateDir,
		UpstreamBase:     upstream,
		DefaultMaxTokens: 100,
		Prices: map[string]Price{
			testModel:       {InputUSDPerMTok: 1, OutputUSDPerMTok: 2},
			"other-model":   {InputUSDPerMTok: 0.5, OutputUSDPerMTok: 0.5},
			"retired-model": {InputUSDPerMTok: 1, OutputUSDPerMTok: 1},
		},
		Tiers:          map[string]uint64{testModel: 1, "other-model": 25},
		DisabledModels: []string{"retired-model"},
		ManagementKey:  testMgmtKey,
	}
	cfg.applyDefaults()
	return cfg
}

func newHarness(t *testing.T, mutate func(*Config)) *harness {
	t.Helper()
	h := &harness{t: t, up: newFakeUpstream(t), logs: &syncBuffer{}}
	h.cfg = testConfig(h.up.URL(), t.TempDir())
	if mutate != nil {
		mutate(h.cfg)
	}
	if err := h.cfg.Validate(); err != nil {
		t.Fatalf("config: %v", err)
	}
	logger := NewLogger(h.logs)
	store, err := OpenStore(h.cfg.StateDir, logger)
	if err != nil {
		t.Fatal(err)
	}
	h.store = store
	h.srv = NewServer(h.cfg, store, logger)
	h.srv.now = func() time.Time { return time.Now().Add(time.Duration(h.skew.Load())) }
	h.ts = httptest.NewServer(h.srv.Handler())
	t.Cleanup(h.ts.Close)
	return h
}

// do sends a request with an optional bearer and JSON body and decodes a
// JSON response into a map (nil when the body is not a JSON object).
func (h *harness) do(method, path, bearer string, body any) (int, map[string]any) {
	h.t.Helper()
	resp := h.raw(method, path, bearer, body)
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if len(data) > 0 {
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		_ = dec.Decode(&out)
	}
	return resp.StatusCode, out
}

func (h *harness) raw(method, path, bearer string, body any) *http.Response {
	h.t.Helper()
	return h.rawCtx(context.Background(), method, path, bearer, body)
}

func (h *harness) rawCtx(ctx context.Context, method, path, bearer string, body any) *http.Response {
	h.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		data, err := json.Marshal(b)
		if err != nil {
			h.t.Fatal(err)
		}
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, h.ts.URL+path, rd)
	if err != nil {
		h.t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if rd != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	return resp
}

// rawBody returns a GET response body with surrounding space trimmed.
func (h *harness) rawBody(method, path, bearer string) string {
	h.t.Helper()
	resp := h.raw(method, path, bearer, nil)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatal(err)
	}
	return strings.TrimSpace(string(data))
}

func (h *harness) mgmt(method, path string, body any) (int, map[string]any) {
	h.t.Helper()
	return h.do(method, path, testMgmtKey, body)
}

// createKey issues a key and returns the plaintext key and its hash.
func (h *harness) createKey(limit float64, expires string) (string, string) {
	h.t.Helper()
	status, out := h.mgmt("POST", "/v1/keys", map[string]any{
		"name": "test", "limit": limit, "expires_at": expires, "include_byok_in_limit": true,
	})
	if status != http.StatusCreated {
		h.t.Fatalf("create: status %d %v", status, out)
	}
	data := out["data"].(map[string]any)
	return out["key"].(string), data["hash"].(string)
}

func chatBody(model, prompt string, stream bool) map[string]any {
	return map[string]any{
		"model":    model,
		"stream":   stream,
		"messages": []any{map[string]any{"role": "user", "content": prompt}},
	}
}

// usageNano returns the key's settled usage, reservations and limit.
func (h *harness) usageNano(hash string) (int64, int64, int64) {
	h.t.Helper()
	u, r, l, ok := h.store.accounting(hash)
	if !ok {
		h.t.Fatalf("no key %s", hashPrefix(hash))
	}
	return u, r, l
}

// waitSettled waits until no reservation is outstanding for hash.
func (h *harness) waitSettled(hash string) {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, r, _ := h.usageNano(hash); r == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatalf("reservation for %s never settled", hashPrefix(hash))
}

func num(t *testing.T, v any) float64 {
	t.Helper()
	n, ok := v.(json.Number)
	if !ok {
		t.Fatalf("not a number: %#v", v)
	}
	f, err := n.Float64()
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
