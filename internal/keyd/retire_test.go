package keyd

import (
	"bufio"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// reportedUsage reads a key's usage the way serverd does, over the API.
func (h *harness) reportedUsage(hash string) float64 {
	h.t.Helper()
	status, out := h.mgmt("GET", "/v1/keys/"+hash, nil)
	if status != http.StatusOK {
		h.t.Fatalf("GET key: %d", status)
	}
	return num(h.t, out["data"].(map[string]any)["usage"])
}

// openStream starts a stream and returns it once its first chunk arrived.
func (h *harness) openStream(key string) (*http.Response, *bufio.Reader) {
	h.t.Helper()
	resp := h.raw("POST", "/v1/chat/completions", key, chatBody(testModel, "hi", true))
	h.t.Cleanup(func() { resp.Body.Close() })
	br := bufio.NewReader(resp.Body)
	if line := readEvent(h.t, br); !strings.Contains(line, "hello") {
		h.t.Fatalf("first event %q", line)
	}
	return resp, br
}

// assertRetiredStream reads the stream to its end. The fake upstream hangs
// until its request is cancelled, so reaching the end proves it was.
func assertRetiredStream(t *testing.T, br *bufio.Reader) {
	t.Helper()
	rest := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(br)
		rest <- string(data)
	}()
	select {
	case got := <-rest:
		if !strings.Contains(got, keyRetiredMsg) || strings.Contains(got, "[DONE]") {
			t.Fatalf("retired stream ended with %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stream outlived its key")
	}
}

func (h *harness) worstOf(stream bool) int64 {
	raw := mustJSON(h.t, chatBody(testModel, "hi", stream))
	return newRate(h.cfg.Prices[testModel]).worstCase(len(raw), h.cfg.DefaultMaxTokens)
}

// serverd disables a key, reads its usage once and bills the lease from it,
// so streams still running must be in that number and must not continue.
func TestDisableMidStreamSettlesBeforePatchReturns(t *testing.T) {
	h := newHarness(t, nil)
	h.up.set(func(b *upstreamBehavior) { b.hangAfterFirst = true })
	key, hash := h.createKey(1, testExpiry)
	_, br1 := h.openStream(key)
	_, br2 := h.openStream(key)
	other, otherHash := h.createKey(1, testExpiry)
	h.openStream(other)

	want := usd(2 * h.worstOf(true))
	status, out := h.mgmt("PATCH", "/v1/keys/"+hash, map[string]any{"disabled": true})
	if status != http.StatusOK {
		t.Fatal(status)
	}
	data := assertKeyData(t, out["data"])
	if data["disabled"] != true || num(t, data["usage"]) != want {
		t.Fatalf("PATCH: disabled %v usage %v, want %v", data["disabled"], data["usage"], want)
	}
	if got := h.reportedUsage(hash); got != want {
		t.Fatalf("usage after disable %v, want %v", got, want)
	}
	assertRetiredStream(t, br1)
	assertRetiredStream(t, br2)
	if got := h.reportedUsage(hash); got != want {
		t.Fatalf("usage changed after the streams ended: %v, want %v", got, want)
	}
	// The final usage is on disk too.
	s2, err := OpenStore(h.cfg.StateDir, NewLogger(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	if u, _, _, _ := s2.accounting(hash); usd(u) != want {
		t.Fatalf("persisted usage %v, want %v", usd(u), want)
	}
	// Another key's stream is untouched.
	if u, r, _ := h.usageNano(otherHash); u != 0 || r != h.worstOf(true) {
		t.Fatalf("other key: usage %d reserved %d", u, r)
	}
	h.mgmt("DELETE", "/v1/keys/"+otherHash, nil)
}

func TestDisableDuringNonStream(t *testing.T) {
	h := newHarness(t, nil)
	h.up.set(func(b *upstreamBehavior) { b.hang = true })
	key, hash := h.createKey(1, testExpiry)
	type result struct {
		status int
		body   string
	}
	done := make(chan result, 1)
	go func() {
		req, _ := http.NewRequest("POST", h.ts.URL+"/v1/chat/completions", strings.NewReader(string(mustJSON(t, chatBody(testModel, "hi", false)))))
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := h.ts.Client().Do(req)
		if err != nil {
			done <- result{body: err.Error()}
			return
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		done <- result{resp.StatusCode, string(data)}
	}()
	for deadline := time.Now().Add(5 * time.Second); len(h.up.recorded()) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("request never reached the upstream")
		}
		time.Sleep(time.Millisecond)
	}
	_, out := h.mgmt("PATCH", "/v1/keys/"+hash, map[string]any{"disabled": true})
	if got, want := num(t, out["data"].(map[string]any)["usage"]), usd(h.worstOf(false)); got != want {
		t.Fatalf("usage %v, want %v", got, want)
	}
	select {
	case r := <-done:
		if r.status != http.StatusUnauthorized || !strings.Contains(r.body, keyRetiredMsg) {
			t.Fatalf("response %d %s", r.status, r.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request outlived its key")
	}
}

// A stream whose usage was already relayed is charged that, not the worst
// case, when the key is retired before the upstream closes the stream.
func TestDisableAfterUsageChargesActual(t *testing.T) {
	h := newHarness(t, nil)
	h.up.set(func(b *upstreamBehavior) { b.hangAfterUsage = true })
	key, hash := h.createKey(1, testExpiry)
	_, br := h.openStream(key)
	for !strings.Contains(readEvent(t, br), `"usage"`) {
	}
	h.mgmt("PATCH", "/v1/keys/"+hash, map[string]any{"disabled": true})
	if got, want := h.reportedUsage(hash), usd(10*nanoIn+5*nanoOut); got != want {
		t.Fatalf("usage %v, want %v", got, want)
	}
	assertRetiredStream(t, br)
}

func TestDeleteMidStream(t *testing.T) {
	h := newHarness(t, nil)
	h.up.set(func(b *upstreamBehavior) { b.hangAfterFirst = true })
	key, hash := h.createKey(1, testExpiry)
	_, br := h.openStream(key)
	if status, _ := h.mgmt("DELETE", "/v1/keys/"+hash, nil); status != http.StatusOK {
		t.Fatal(status)
	}
	if u, r, _ := h.usageNano(hash); u != h.worstOf(true) || r != 0 {
		t.Fatalf("usage %d reserved %d", u, r)
	}
	assertRetiredStream(t, br)
}

func TestExpiryMidStream(t *testing.T) {
	h := newHarness(t, nil)
	h.up.set(func(b *upstreamBehavior) { b.hangAfterFirst = true })
	key, hash := h.createKey(1, time.Now().Add(time.Second).UTC().Format(time.RFC3339Nano))
	_, br := h.openStream(key)
	if got := h.reportedUsage(hash); got != 0 {
		t.Fatalf("usage before expiry %v", got)
	}
	assertRetiredStream(t, br)
	if got, want := h.reportedUsage(hash), usd(h.worstOf(true)); got != want {
		t.Fatalf("usage after expiry %v, want %v", got, want)
	}
}
