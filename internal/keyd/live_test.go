package keyd

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// TestLiveOllama runs keyd in-process against a real OpenAI-compatible
// upstream. Set KEYD_LIVE_UPSTREAM (e.g. http://127.0.0.1:11434/v1) and
// optionally KEYD_LIVE_MODEL (default qwen2.5:7b).
func TestLiveOllama(t *testing.T) {
	upstream := os.Getenv("KEYD_LIVE_UPSTREAM")
	if upstream == "" {
		t.Skip("KEYD_LIVE_UPSTREAM not set")
	}
	model := os.Getenv("KEYD_LIVE_MODEL")
	if model == "" {
		model = "qwen2.5:7b"
	}
	logs := &syncBuffer{}
	cfg := &Config{
		StateDir:         t.TempDir(),
		UpstreamBase:     upstream,
		DefaultMaxTokens: 64,
		Prices:           map[string]Price{model: {InputUSDPerMTok: 0.2, OutputUSDPerMTok: 0.6}},
		Tiers:            map[string]uint64{model: 1},
		ManagementKey:    testMgmtKey,
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	logger := NewLogger(logs)
	store, err := OpenStore(cfg.StateDir, logger)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(cfg, store, logger)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	h := &harness{t: t, cfg: cfg, store: store, srv: srv, ts: ts, logs: logs}

	expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	key, hash := h.createKey(0.01, expires)
	const canary = "CANARY-LIVE-3c9d"

	body := chatBody(model, canary+" Reply with one word: hi", false)
	body["max_tokens"] = 16
	status, out := h.do("POST", "/v1/chat/completions", key, body)
	if status != http.StatusOK {
		t.Fatalf("non-stream: %d %v", status, out)
	}
	usage, _ := out["usage"].(map[string]any)
	if usage == nil || num(t, usage["cost"]) <= 0 {
		t.Fatalf("non-stream usage: %v", out["usage"])
	}
	u1, _, _ := h.usageNano(hash)
	if u1 <= 0 {
		t.Fatalf("usage after non-stream = %d", u1)
	}

	body = chatBody(model, canary+" Count to three.", true)
	body["max_tokens"] = 16
	resp := h.raw("POST", "/v1/chat/completions", key, body)
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("stream: %d %v", resp.StatusCode, err)
	}
	var reported *chatUsage
	for line := range bytes.Lines(data) {
		payload, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok || string(bytes.TrimSpace(payload)) == "[DONE]" {
			continue
		}
		var chunk struct {
			Usage *chatUsage `json:"usage"`
		}
		if err := json.Unmarshal(payload, &chunk); err != nil {
			t.Fatal(err)
		}
		if chunk.Usage != nil {
			reported = chunk.Usage
		}
	}
	if reported == nil || reported.PromptTokens <= 0 || reported.CompletionTokens <= 0 {
		t.Fatalf("missing or invalid stream usage: %+v", reported)
	}
	h.waitSettled(hash)
	u2, _, _ := h.usageNano(hash)
	// $0.20 / $0.60 per million tokens is 200 / 600 nano-USD per token.
	if want := reported.PromptTokens*200 + reported.CompletionTokens*600; u2-u1 != want {
		t.Fatalf("stream charged %d nano-USD, want %d for %+v", u2-u1, want, reported)
	}

	status, out = h.mgmt("GET", "/v1/keys/"+hash, nil)
	if status != http.StatusOK || num(t, out["data"].(map[string]any)["usage"]) <= 0 {
		t.Fatalf("GET usage: %d %v", status, out)
	}
	status, out = h.mgmt("DELETE", "/v1/keys/"+hash, nil)
	if status != http.StatusOK || out["deleted"] != true {
		t.Fatalf("DELETE: %d %v", status, out)
	}
	if status, _ = h.mgmt("GET", "/v1/keys/"+hash, nil); status != http.StatusNotFound {
		t.Fatalf("GET after delete: %d", status)
	}
	if l := logs.String(); strings.Contains(l, canary) || strings.Contains(l, key) {
		t.Fatal("live log leaked the prompt or key")
	}
}
