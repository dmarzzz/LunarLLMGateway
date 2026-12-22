package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// A gateway outside a confidential VM (docs/PLAIN.md) answers /attestation
// with the edge's fixed 404 (cmd/edge, noAttestation). No set of flags may
// turn that into a pass, and the output must carry the reason.
func TestNoAttestationFails(t *testing.T) {
	const reason = "no attestation in this deployment: it does not run in a confidential VM and the operator can read prompts"
	e := newEnv(t)
	srv := tlsServer(t, e.cert, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"`+reason+`"}`+"\n")
	}))
	pin := strings.Repeat("ab", 32)
	for name, extra := range map[string][]string{
		"no pins":   nil,
		"mock":      {"--mock-pubkey", e.pubHex},
		"dstack":    {"--verifier-url", srv.URL, "--compose-hash", pin, "--os-image-hash", pin},
		"lunar key": {"--verifier-url", srv.URL, "--compose-hash", pin, "--os-image-hash", pin, "--print-lunar-key"},
	} {
		args := append([]string{"--url", srv.URL, "--manifest", e.manifest, "--ca", e.ca}, extra...)
		code, out := runVerify(t, args...)
		expectFail(t, code, out, "fetch attestation: HTTP 404")
		if !strings.Contains(out, reason) {
			t.Fatalf("%s: the reason is missing:\n%s", name, out)
		}
		for _, word := range []string{"VERIFIED", "PASS", "MANUAL"} {
			if strings.Contains(out, word) {
				t.Fatalf("%s: output holds %q:\n%s", name, word, out)
			}
		}
	}
}
