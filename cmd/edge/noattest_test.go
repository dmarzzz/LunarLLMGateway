package main

import (
	"encoding/json"
	"net/http"
	"testing"
)

// With --attest=none the keyd origin answers /attestation itself: 404, the
// fixed reason, and nothing a verifier could read as evidence.
func TestNoAttestation(t *testing.T) {
	f := newFixture(t)
	f.cfg.attest = noAttest
	h, err := newMux(roleKeyd, f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"/attestation", "/attestation?nonce=00&lunar_key=1"} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			rec := do(t, h, method, target)
			if rec.Code != http.StatusNotFound || rec.Header().Get("X-Backend") != "" {
				t.Fatalf("%s %s: code %d, backend %q", method, target, rec.Code, rec.Header().Get("X-Backend"))
			}
			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if len(body) != 1 || body["error"] != noAttestation {
				t.Fatalf("%s %s: body %s", method, target, rec.Body)
			}
		}
	}
	// The other routes of the origin are as with an attest service.
	if rec := do(t, h, http.MethodGet, "/v1/models"); rec.Header().Get("X-Backend") != "keyd" {
		t.Fatalf("/v1/models: code %d, backend %q", rec.Code, rec.Header().Get("X-Backend"))
	}
	if rec := do(t, h, http.MethodGet, "/v1/keys"); rec.Code != http.StatusNotFound {
		t.Fatalf("/v1/keys: code %d", rec.Code)
	}
}
