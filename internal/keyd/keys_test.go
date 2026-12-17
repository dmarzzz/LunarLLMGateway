package keyd

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAuthKeyFormat(t *testing.T) {
	a, ha, err := newKey()
	if err != nil {
		t.Fatal(err)
	}
	b, hb, _ := newKey()
	if a == b || ha == hb {
		t.Fatal("keys repeat")
	}
	if !strings.HasPrefix(a, keyPrefix) || len(a) != len(keyPrefix)+64 || !validHash(ha) || ha != hashKey(a) {
		t.Fatalf("bad key %q / %q", a, ha)
	}
}

func TestAuthInferenceRejections(t *testing.T) {
	h := newHarness(t, nil)
	good, _ := h.createKey(1, testExpiry)
	disabledKey, disabledHash := h.createKey(1, testExpiry)
	deletedKey, deletedHash := h.createKey(1, testExpiry)
	if s, _ := h.mgmt("PATCH", "/v1/keys/"+disabledHash, map[string]any{"disabled": true}); s != http.StatusOK {
		t.Fatal(s)
	}
	if s, _ := h.mgmt("DELETE", "/v1/keys/"+deletedHash, nil); s != http.StatusOK {
		t.Fatal(s)
	}
	cases := map[string]string{
		"missing":  "",
		"garbage":  "sk-keyd-garbage",
		"disabled": disabledKey,
		"deleted":  deletedKey,
		"mgmt":     testMgmtKey,
	}
	for name, key := range cases {
		status, out := h.do("POST", "/v1/chat/completions", key, chatBody(testModel, "hi", false))
		if status != http.StatusUnauthorized {
			t.Errorf("%s key: %d, want 401", name, status)
			continue
		}
		assertError(t, out, http.StatusUnauthorized)
	}
	// Non-Bearer scheme with a valid key.
	req, _ := http.NewRequest("POST", h.ts.URL+"/v1/chat/completions", strings.NewReader(`{"model":"test-model","messages":[]}`))
	req.Header.Set("Authorization", "Basic "+good)
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("non-bearer: %d", resp.StatusCode)
	}
	if n := len(h.up.recorded()); n != 0 {
		t.Fatalf("upstream saw %d rejected requests", n)
	}
	if status, _ := h.do("POST", "/v1/chat/completions", good, chatBody(testModel, "hi", false)); status != http.StatusOK {
		t.Fatalf("good key: %d", status)
	}
}

func TestAuthReenabledKeyWorks(t *testing.T) {
	h := newHarness(t, nil)
	key, hash := h.createKey(1, testExpiry)
	h.mgmt("PATCH", "/v1/keys/"+hash, map[string]any{"disabled": true})
	if s, _ := h.do("POST", "/v1/chat/completions", key, chatBody(testModel, "hi", false)); s != http.StatusUnauthorized {
		t.Fatalf("disabled: %d", s)
	}
	h.mgmt("PATCH", "/v1/keys/"+hash, map[string]any{"disabled": false})
	if s, _ := h.do("POST", "/v1/chat/completions", key, chatBody(testModel, "hi", false)); s != http.StatusOK {
		t.Fatalf("re-enabled: %d", s)
	}
}

func TestExpiredKeyRejected(t *testing.T) {
	h := newHarness(t, nil)
	exp := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	key, hash := h.createKey(1, exp)
	if s, _ := h.do("POST", "/v1/chat/completions", key, chatBody(testModel, "hi", false)); s != http.StatusOK {
		t.Fatalf("before expiry: %d", s)
	}
	h.skew.Store(int64(2 * time.Hour))
	if s, _ := h.do("POST", "/v1/chat/completions", key, chatBody(testModel, "hi", false)); s != http.StatusUnauthorized {
		t.Fatalf("after expiry: %d", s)
	}
	// Exactly at expiry is already expired (now >= expires_at).
	k, _ := h.store.get(hash)
	if _, err := h.store.authenticate(key, k.ExpiresAt); err == nil {
		t.Fatal("key usable at its expiry instant")
	}
	if _, err := h.store.authenticate(key, k.ExpiresAt.Add(-time.Nanosecond)); err != nil {
		t.Fatal("key unusable just before expiry")
	}
	// Management still reads an expired key (serverd settles after expiry).
	if s, out := h.mgmt("GET", "/v1/keys/"+hash, nil); s != http.StatusOK || num(t, out["data"].(map[string]any)["usage"]) <= 0 {
		t.Fatalf("get expired: %d %v", s, out)
	}
}

func TestExpiryFractionalSecondsParsed(t *testing.T) {
	for _, raw := range []string{"2030-01-01T00:00:00Z", "2030-01-01T00:00:00.000Z", "2030-01-01T00:00:00.5Z"} {
		if _, err := parseExpiry(raw); err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
	}
	if _, err := parseExpiry("2030-01-01 00:00:00"); err == nil {
		t.Fatal("accepted a non-RFC3339 timestamp")
	}
}

func TestAuthUpstreamNeverSeesClientKey(t *testing.T) {
	h := newHarness(t, func(c *Config) { c.UpstreamKey = "upstream-secret" })
	key, _ := h.createKey(1, testExpiry)
	h.do("POST", "/v1/chat/completions", key, chatBody(testModel, "hi", false))
	h.do("POST", "/v1/chat/completions", key, chatBody(testModel, "hi", true))
	reqs := h.up.recorded()
	if len(reqs) != 2 {
		t.Fatalf("upstream saw %d requests", len(reqs))
	}
	for _, r := range reqs {
		if got := r.Header.Get("Authorization"); got != "Bearer upstream-secret" {
			t.Fatalf("upstream Authorization = %q", got)
		}
		for name, vals := range r.Header {
			for _, v := range vals {
				if strings.Contains(v, key) {
					t.Fatalf("client key forwarded upstream in %s", name)
				}
			}
		}
	}
	h2 := newHarness(t, nil)
	key2, _ := h2.createKey(1, testExpiry)
	h2.do("POST", "/v1/chat/completions", key2, chatBody(testModel, "hi", false))
	if got := h2.up.recorded()[0].Header.Get("Authorization"); got != "" {
		t.Fatalf("no upstream key configured but upstream saw Authorization %q", got)
	}
}
