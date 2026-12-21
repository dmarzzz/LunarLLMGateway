package keyd

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/dmarzzz/LunarLLMGateway/internal/issuercheck"
)

// keyd must pass the black-box issuer check (docs/ISSUER-CONTRACT.md), run
// here exactly as the issuer-check command runs it, at both levels.
func TestIssuerCheckAgainstKeyd(t *testing.T) {
	h := newHarness(t, func(c *Config) {
		c.DefaultMaxTokens = 1024
		// Hold every upstream call for a moment, so that the parallel
		// requests of the limit check are in flight together.
		target, err := url.Parse(c.UpstreamBase)
		if err != nil {
			t.Fatal(err)
		}
		proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: target.Scheme, Host: target.Host})
		proxy.FlushInterval = -1
		proxy.ErrorLog = log.New(io.Discard, "", 0)
		slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(150 * time.Millisecond)
			proxy.ServeHTTP(w, r)
		}))
		t.Cleanup(slow.Close)
		c.UpstreamBase = slow.URL + "/v1"
	})
	// The model writes as many tokens as it is allowed, and a stream stays
	// open after its first chunk until keyd stops it.
	h.up.set(func(b *upstreamBehavior) {
		b.completionTokens = -1
		b.gate = make(chan struct{})
	})

	var out, errOut bytes.Buffer
	code := issuercheck.Main([]string{
		"--base", h.ts.URL,
		"--inference-base", h.ts.URL + "/v1",
		"--model", testModel,
		"--input-usd-per-mtok", "1",
		"--output-usd-per-mtok", "2",
		"--grace", "50ms",
		"--expiry-lead", "2s",
	}, func(name string) string {
		if name == issuercheck.ManagementKeyEnv {
			return testMgmtKey
		}
		return ""
	}, &out, &errOut)
	t.Logf("issuer-check output:\n%s%s", out.String(), errOut.String())
	if code != 0 {
		t.Fatalf("issuer-check exit code %d, want 0", code)
	}
	for _, name := range []string{
		"auth", "create", "get", "list", "disable", "get-disabled", "delete", "delete-again", "retire-deleted", "delete-enabled",
		"cap-parallel", "usage-final-after-disable", "disabled-key-refused", "expired-key-refused",
	} {
		if !strings.Contains(out.String(), "ok    "+name+" ") {
			t.Errorf("check %q did not pass", name)
		}
	}
	if strings.Contains(out.String(), "FAIL") {
		t.Error("a check failed")
	}
	// With every request in flight together, keyd's reservations admit the
	// two requests the limit covers and refuse the rest with 402.
	if !strings.Contains(out.String(), "2 of 8 parallel requests served (statuses 2x200 6x402)") {
		t.Error("keyd did not serve exactly 2 of the 8 parallel requests")
	}
	if n := h.store.Len(); n != 0 {
		t.Errorf("the check left %d keys behind", n)
	}
	if strings.Contains(out.String()+errOut.String(), testMgmtKey) || strings.Contains(out.String(), keyPrefix) {
		t.Error("the check printed a key")
	}
}
