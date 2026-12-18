package keyd

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// test-model costs 1000 nano-USD per input token, 2000 per output token.
const (
	nanoIn  = 1000
	nanoOut = 2000
)

func TestProxyNonStreamUsageCharged(t *testing.T) {
	h := newHarness(t, nil)
	key, hash := h.createKey(1, testExpiry)
	status, out := h.do("POST", "/v1/chat/completions", key, chatBody(testModel, "hi", false))
	if status != http.StatusOK {
		t.Fatalf("status %d %v", status, out)
	}
	want := int64(10*nanoIn + 5*nanoOut)
	usage := out["usage"].(map[string]any)
	if got := num(t, usage["cost"]); got != usd(want) {
		t.Fatalf("usage.cost = %v, want %v", got, usd(want))
	}
	if num(t, usage["prompt_tokens"]) != 10 || num(t, usage["completion_tokens"]) != 5 {
		t.Fatalf("usage tokens altered: %v", usage)
	}
	choices := out["choices"].([]any)
	if choices[0].(map[string]any)["message"].(map[string]any)["content"] != "hello" {
		t.Fatalf("completion altered: %v", out)
	}
	u, r, _ := h.usageNano(hash)
	if u != want || r != 0 {
		t.Fatalf("usage %d reserved %d, want %d 0", u, r, want)
	}
	_, got := h.mgmt("GET", "/v1/keys/"+hash, nil)
	if g := num(t, got["data"].(map[string]any)["usage"]); g != usd(want) || g <= 0 {
		t.Fatalf("GET usage = %v, want %v", g, usd(want))
	}
}

func TestProxyNonStreamMissingUsageChargesWorst(t *testing.T) {
	h := newHarness(t, nil)
	h.up.set(func(b *upstreamBehavior) { b.noUsage = true })
	key, hash := h.createKey(1, testExpiry)
	body := chatBody(testModel, "hi", false)
	raw, _ := json.Marshal(body)
	if status, _ := h.do("POST", "/v1/chat/completions", key, body); status != http.StatusOK {
		t.Fatal(status)
	}
	want := newRate(h.cfg.Prices[testModel]).worstCase(len(raw), h.cfg.DefaultMaxTokens)
	if u, r, _ := h.usageNano(hash); u != want || r != 0 {
		t.Fatalf("usage %d reserved %d, want worst %d", u, r, want)
	}
}

func TestProxyMaxTokensRewrite(t *testing.T) {
	h := newHarness(t, nil)
	key, _ := h.createKey(1, testExpiry)
	cases := []struct {
		set  map[string]any
		want int64
	}{
		{nil, 100},
		{map[string]any{"max_tokens": 16}, 16},
		{map[string]any{"max_tokens": 5000}, 100},
		{map[string]any{"max_completion_tokens": 20}, 20},
		{map[string]any{"max_completion_tokens": 30, "max_tokens": 40}, 30},
	}
	for i, c := range cases {
		body := chatBody(testModel, "hi", false)
		for k, v := range c.set {
			body[k] = v
		}
		if status, _ := h.do("POST", "/v1/chat/completions", key, body); status != http.StatusOK {
			t.Fatalf("case %d: %d", i, status)
		}
		reqs := h.up.recorded()
		sent := reqs[len(reqs)-1].Body
		if got, _ := sent["max_tokens"].(json.Number).Int64(); got != c.want {
			t.Fatalf("case %d: forwarded max_tokens %d, want %d", i, got, c.want)
		}
		if _, ok := sent["max_completion_tokens"]; ok {
			t.Fatalf("case %d: max_completion_tokens forwarded", i)
		}
		if sent["model"] != testModel || sent["messages"] == nil {
			t.Fatalf("case %d: body altered: %v", i, sent)
		}
	}
	for _, bad := range []map[string]any{{"max_tokens": 0}, {"max_tokens": -1}, {"max_tokens": "10"}, {"max_tokens": 1.5}, {"n": 2}, {"stream": "yes"}} {
		body := chatBody(testModel, "hi", false)
		for k, v := range bad {
			body[k] = v
		}
		if status, _ := h.do("POST", "/v1/chat/completions", key, body); status != http.StatusBadRequest {
			t.Fatalf("%v: %d, want 400", bad, status)
		}
	}
}

func TestProxyUnknownOrDisabledModel400(t *testing.T) {
	h := newHarness(t, nil)
	key, hash := h.createKey(1, testExpiry)
	for _, model := range []any{"nope", "retired-model", "", 7, nil} {
		body := chatBody("", "hi", false)
		body["model"] = model
		status, out := h.do("POST", "/v1/chat/completions", key, body)
		if status != http.StatusBadRequest {
			t.Fatalf("model %v: %d", model, status)
		}
		assertError(t, out, http.StatusBadRequest)
	}
	if status, _ := h.do("POST", "/v1/chat/completions", key, "not json"); status != http.StatusBadRequest {
		t.Fatalf("non-JSON body: %d", status)
	}
	if len(h.up.recorded()) != 0 {
		t.Fatal("upstream called for invalid requests")
	}
	if u, r, _ := h.usageNano(hash); u != 0 || r != 0 {
		t.Fatalf("invalid requests charged: %d %d", u, r)
	}
}

func TestProxyBodyTooLarge413(t *testing.T) {
	h := newHarness(t, nil)
	key, _ := h.createKey(1, testExpiry)
	status, _ := h.do("POST", "/v1/chat/completions", key, chatBody(testModel, strings.Repeat("x", maxChatBody), false))
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d, want 413", status)
	}
}

func TestProxyUpstream500NoCharge(t *testing.T) {
	h := newHarness(t, nil)
	h.up.set(func(b *upstreamBehavior) { b.status = 500; b.errBody = `{"error":"internal detail"}` })
	key, hash := h.createKey(1, testExpiry)
	for _, stream := range []bool{false, true} {
		status, out := h.do("POST", "/v1/chat/completions", key, chatBody(testModel, "hi", stream))
		if status != http.StatusBadGateway {
			t.Fatalf("stream=%v: %d, want 502", stream, status)
		}
		assertError(t, out, http.StatusBadGateway)
		if strings.Contains(out["error"].(map[string]any)["message"].(string), "internal detail") {
			t.Fatal("upstream 5xx body relayed")
		}
	}
	if u, r, _ := h.usageNano(hash); u != 0 || r != 0 {
		t.Fatalf("5xx charged: usage %d reserved %d", u, r)
	}
	// A 4xx is relayed as-is, also uncharged.
	h.up.set(func(b *upstreamBehavior) { b.status = 404; b.errBody = `{"error":{"message":"model not found"}}` })
	status, out := h.do("POST", "/v1/chat/completions", key, chatBody(testModel, "hi", false))
	if status != http.StatusNotFound || out["error"].(map[string]any)["message"] != "model not found" {
		t.Fatalf("4xx relay: %d %v", status, out)
	}
	if u, _, _ := h.usageNano(hash); u != 0 {
		t.Fatal("4xx charged")
	}
}

func TestProxyUpstreamConnectFailure502(t *testing.T) {
	h := newHarness(t, func(c *Config) { c.UpstreamBase = "http://127.0.0.1:1/v1" })
	key, hash := h.createKey(1, testExpiry)
	status, out := h.do("POST", "/v1/chat/completions", key, chatBody(testModel, "hi", false))
	if status != http.StatusBadGateway {
		t.Fatalf("status %d", status)
	}
	assertError(t, out, http.StatusBadGateway)
	if u, r, _ := h.usageNano(hash); u != 0 || r != 0 {
		t.Fatalf("connect failure charged: %d %d", u, r)
	}
}

// readEvent returns the next non-empty SSE line.
func readEvent(t *testing.T, br *bufio.Reader) string {
	t.Helper()
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("stream read: %v", err)
		}
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
}

func TestProxyStreamIncrementalAndUsage(t *testing.T) {
	h := newHarness(t, nil)
	gate := make(chan struct{})
	h.up.set(func(b *upstreamBehavior) { b.gate = gate })
	key, hash := h.createKey(1, testExpiry)
	resp := h.raw("POST", "/v1/chat/completions", key, chatBody(testModel, "hi", true))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream response %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	br := bufio.NewReader(resp.Body)
	// The first chunk arrives while the upstream is still held at the gate.
	got := make(chan string, 1)
	go func() {
		line, _ := br.ReadString('\n')
		got <- line
	}()
	select {
	case line := <-got:
		if !strings.Contains(line, `"hello"`) {
			t.Fatalf("first line %q", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first chunk was buffered until the upstream finished")
	}
	close(gate)
	rest, err := io.ReadAll(br)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rest), " world") || !strings.Contains(string(rest), "data: [DONE]") || !strings.Contains(string(rest), `"usage"`) {
		t.Fatalf("rest of stream: %s", rest)
	}
	sent := h.up.recorded()[0].Body
	opts, _ := sent["stream_options"].(map[string]any)
	if opts["include_usage"] != true {
		t.Fatalf("include_usage not requested upstream: %v", sent["stream_options"])
	}
	h.waitSettled(hash)
	if u, _, _ := h.usageNano(hash); u != 10*nanoIn+5*nanoOut {
		t.Fatalf("stream usage %d", u)
	}
}

func TestProxyForwardsOnlyKnownFields(t *testing.T) {
	h := newHarness(t, nil)
	key, _ := h.createKey(1, testExpiry)
	body := chatBody(testModel, "hi", true)
	body["stream_options"] = map[string]any{"include_usage": false, "continuous_usage_stats": true}
	body["temperature"] = 0.5
	body["best_of"] = 8
	body["models"] = []string{"expensive-model"}
	body["chat_template"] = "x"
	resp := h.raw("POST", "/v1/chat/completions", key, body)
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatal(resp.StatusCode)
	}
	sent := h.up.recorded()[0].Body
	for _, f := range []string{"best_of", "models", "chat_template"} {
		if _, ok := sent[f]; ok {
			t.Errorf("%s forwarded", f)
		}
	}
	if num(t, sent["temperature"]) != 0.5 || sent["messages"] == nil {
		t.Fatalf("known fields altered: %v", sent)
	}
	if got := string(mustJSON(t, sent["stream_options"])); got != `{"include_usage":true}` {
		t.Fatalf("stream_options = %s", got)
	}
}

// TestProxyFoldedFieldsRejected: Go's encoding/json (so Ollama) matches field
// names under Unicode case folding. A variant spelling that keyd forwarded
// would override the enforced cap, as the first check here demonstrates.
func TestProxyFoldedFieldsRejected(t *testing.T) {
	type upstreamView struct {
		MaxTokens int64 `json:"max_tokens"`
		Stream    bool  `json:"stream"`
	}
	var v upstreamView
	if err := json.Unmarshal([]byte(`{"max_tokens":2,"max_token\u017f":25}`), &v); err != nil || v.MaxTokens != 25 {
		t.Fatalf("decoder no longer folds names: %+v %v", v, err)
	}

	h := newHarness(t, nil)
	key, hash := h.createKey(1, testExpiry)
	for _, extra := range []string{
		`"max_token\u017f":25`,
		`"max_to\u212aens":25`,
		`"max_tokenſ":25`,
		`"MAX_TOKENS":25`,
		`"max_completion_to\u212aens":25`,
		`"max_completion_token\u017f":25`,
		`"\u017ftream":true`,
		`"\u017ftream_options":{}`,
		`"stream_option\u017f":{}`,
		`"stream_options":{"include_u\u017fage":false}`,
		`"stream_options":{"Include_Usage":false}`,
		`"N":4`,
		`"Model":"other-model"`,
	} {
		for _, stream := range []string{"false", "true"} {
			body := `{"model":"` + testModel + `","messages":[{"role":"user","content":"hi"}],"max_tokens":2,"stream":` + stream + `,` + extra + `}`
			status, out := h.do("POST", "/v1/chat/completions", key, body)
			if status != http.StatusBadRequest {
				t.Errorf("%s stream=%s: %d, want 400", extra, stream, status)
				continue
			}
			assertError(t, out, http.StatusBadRequest)
		}
	}
	if n := len(h.up.recorded()); n != 0 {
		t.Fatalf("%d folded requests reached the upstream", n)
	}
	if u, r, _ := h.usageNano(hash); u != 0 || r != 0 {
		t.Fatalf("rejected requests charged: %d %d", u, r)
	}

	// What is forwarded decodes to the enforced values. A name that folds to
	// nothing known is dropped, and the last exact duplicate is what keyd
	// both enforces and forwards.
	status, _ := h.do("POST", "/v1/chat/completions", key,
		`{"model":"`+testModel+`","messages":[],"max_tokens":50,"max_tokens":2,"max_tokens ":25}`)
	if status != http.StatusOK {
		t.Fatal(status)
	}
	v = upstreamView{}
	if err := json.Unmarshal(mustJSON(t, h.up.recorded()[0].Body), &v); err != nil || v.MaxTokens != 2 || v.Stream {
		t.Fatalf("upstream sees %+v %v", v, err)
	}
}

func TestProxyStreamMissingUsageChargesWorst(t *testing.T) {
	h := newHarness(t, nil)
	h.up.set(func(b *upstreamBehavior) { b.noUsage = true })
	key, hash := h.createKey(1, testExpiry)
	body := chatBody(testModel, "hi", true)
	raw, _ := json.Marshal(body)
	resp := h.raw("POST", "/v1/chat/completions", key, body)
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	h.waitSettled(hash)
	want := newRate(h.cfg.Prices[testModel]).worstCase(len(raw), h.cfg.DefaultMaxTokens)
	if u, _, _ := h.usageNano(hash); u != want {
		t.Fatalf("usage %d, want worst %d", u, want)
	}
}

func TestProxyClientDisconnectCharged(t *testing.T) {
	h := newHarness(t, nil)
	h.up.set(func(b *upstreamBehavior) { b.hangAfterFirst = true })
	key, hash := h.createKey(1, testExpiry)
	body := chatBody(testModel, "hi", true)
	raw, _ := json.Marshal(body)
	ctx, cancel := context.WithCancel(context.Background())
	resp := h.rawCtx(ctx, "POST", "/v1/chat/completions", key, body)
	br := bufio.NewReader(resp.Body)
	if line := readEvent(t, br); !strings.Contains(line, "hello") {
		t.Fatalf("first event %q", line)
	}
	if _, r, _ := h.usageNano(hash); r == 0 {
		t.Fatal("no reservation while streaming")
	}
	cancel()
	resp.Body.Close()
	h.waitSettled(hash)
	want := newRate(h.cfg.Prices[testModel]).worstCase(len(raw), h.cfg.DefaultMaxTokens)
	if u, r, _ := h.usageNano(hash); u != want || r != 0 {
		t.Fatalf("after disconnect usage %d reserved %d, want %d 0", u, r, want)
	}
}

// TestConcurrentStreamsRaceLimit fires 50 concurrent streams at a slow
// upstream that reports the maximum usage; usage plus reservations must never
// exceed the limit.
func TestConcurrentStreamsRaceLimit(t *testing.T) {
	h := newHarness(t, nil)
	h.up.set(func(b *upstreamBehavior) {
		b.delay = 30 * time.Millisecond
		b.promptTokens = 1_000_000 // far above the reservation; clamped
		b.completionTokens = -1    // report the forwarded max_tokens
	})
	body := chatBody(testModel, "same prompt for every request", true)
	raw, _ := json.Marshal(body)
	worst := newRate(h.cfg.Prices[testModel]).worstCase(len(raw), h.cfg.DefaultMaxTokens)
	// Room for exactly 7 worst-case requests over the key's lifetime.
	limit := usd(7*worst + worst/2)
	key, hash := h.createKey(limit, testExpiry)
	_, _, limitN := h.usageNano(hash)

	var violations atomic.Int64
	stop := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			u, r, _ := h.usageNano(hash)
			if u+r > limitN || u > limitN {
				violations.Add(1)
			}
			select {
			case <-stop:
				return
			default:
				time.Sleep(100 * time.Microsecond)
			}
		}
	}()

	const n = 50
	var wg sync.WaitGroup
	var ok200, got402, other atomic.Int64
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			req, _ := http.NewRequest("POST", h.ts.URL+"/v1/chat/completions", strings.NewReader(string(raw)))
			req.Header.Set("Authorization", "Bearer "+key)
			resp, err := h.ts.Client().Do(req)
			if err != nil {
				other.Add(1)
				return
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			switch resp.StatusCode {
			case http.StatusOK:
				ok200.Add(1)
			case http.StatusPaymentRequired:
				got402.Add(1)
			default:
				other.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	h.waitSettled(hash)
	close(stop)
	<-sampled

	u, r, _ := h.usageNano(hash)
	if violations.Load() != 0 {
		t.Fatalf("usage+reserved exceeded the limit %d times", violations.Load())
	}
	if u > limitN || r != 0 {
		t.Fatalf("final usage %d (limit %d) reserved %d", u, limitN, r)
	}
	if other.Load() != 0 {
		t.Fatalf("%d requests failed unexpectedly", other.Load())
	}
	if got402.Load() == 0 || ok200.Load() == 0 {
		t.Fatalf("200s %d, 402s %d: want both", ok200.Load(), got402.Load())
	}
	if ok200.Load() > 7 {
		t.Fatalf("%d requests succeeded, at most 7 fit", ok200.Load())
	}
	if u != ok200.Load()*worst {
		t.Fatalf("usage %d != %d successes x worst %d", u, ok200.Load(), worst)
	}
	if ok200.Load()+got402.Load() != n {
		t.Fatal("request count mismatch")
	}
}
