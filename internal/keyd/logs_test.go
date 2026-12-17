package keyd

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestLogCanaryNoPromptCompletionOrKey sends a canary in prompts, has the
// upstream echo it in completions and error bodies, and checks that neither
// the canary nor the plaintext key reaches keyd's log.
func TestLogCanaryNoPromptCompletionOrKey(t *testing.T) {
	const (
		promptCanary     = "CANARY-PROMPT-5d1e"
		completionCanary = "CANARY-COMPLETION-9b2c"
		errorCanary      = "CANARY-UPSTREAM-ERROR-77aa"
	)
	h := newHarness(t, nil)
	h.up.set(func(b *upstreamBehavior) { b.content = completionCanary + " " + promptCanary })
	key, hash := h.createKey(1, testExpiry)

	// Non-stream and stream completions.
	status, out := h.do("POST", "/v1/chat/completions", key, chatBody(testModel, promptCanary, false))
	if status != http.StatusOK {
		t.Fatal(status)
	}
	if !strings.Contains(out["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"].(string), completionCanary) {
		t.Fatal("completion canary did not reach the client")
	}
	resp := h.raw("POST", "/v1/chat/completions", key, chatBody(testModel, promptCanary, true))
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(data), completionCanary) {
		t.Fatal("stream canary did not reach the client")
	}
	h.waitSettled(hash)

	// Upstream errors echoing the canary (5xx mapped, 4xx relayed).
	for _, code := range []int{500, 400} {
		h.up.set(func(b *upstreamBehavior) {
			b.status = code
			b.errBody = `{"error":{"message":"` + errorCanary + " " + promptCanary + `"}}`
		})
		h.do("POST", "/v1/chat/completions", key, chatBody(testModel, promptCanary, false))
		h.do("POST", "/v1/chat/completions", key, chatBody(testModel, promptCanary, true))
	}
	h.up.set(func(b *upstreamBehavior) { b.status = 0 })

	// Rejected requests carrying the canary: bad model, bad JSON, bad key,
	// a canary as the key, and a canary in the model id and management body.
	h.do("POST", "/v1/chat/completions", key, chatBody(promptCanary, promptCanary, false))
	h.do("POST", "/v1/chat/completions", key, `{"model":"`+promptCanary)
	h.do("POST", "/v1/chat/completions", "sk-keyd-"+promptCanary, chatBody(testModel, promptCanary, false))
	h.do("POST", "/v1/chat/completions", promptCanary, chatBody(testModel, promptCanary, false))
	h.mgmt("POST", "/v1/keys", map[string]any{"name": promptCanary, "limit": 1, "expires_at": testExpiry, "include_byok_in_limit": true})
	h.mgmt("POST", "/v1/keys", map[string]any{"name": promptCanary, "limit": -1})
	h.do("GET", "/v1/keys", promptCanary, nil)
	h.mgmt("GET", "/v1/keys/"+promptCanary, nil)

	// A key that exceeds its limit with a canary prompt.
	small, _ := h.createKey(0.000001, testExpiry)
	if s, _ := h.do("POST", "/v1/chat/completions", small, chatBody(testModel, promptCanary, false)); s != http.StatusPaymentRequired {
		t.Fatalf("expected 402, got %d", s)
	}

	logs := h.logs.String()
	if logs == "" || !strings.Contains(logs, hashPrefix(hash)) {
		t.Fatalf("expected request logs with the hash prefix, got:\n%s", logs)
	}
	for _, secret := range []string{promptCanary, completionCanary, errorCanary, key, small, key[len(keyPrefix):], hash, testMgmtKey} {
		if strings.Contains(logs, secret) {
			t.Fatalf("log contains %q:\n%s", secret, logs)
		}
	}
}
