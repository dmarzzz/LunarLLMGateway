package attest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func tmplBinding() Binding {
	return Binding{ManifestSHA256: vecManifest, TLSSPKISHA256: vecTLS}
}

func get(t *testing.T, h http.Handler, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
	return rec
}

func TestServerMethodNotAllowed(t *testing.T) {
	h := NewHandler(tmplBinding(), testMock(1))
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		rec := get(t, h, m, "/attestation?nonce="+vecNonce)
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodGet {
			t.Fatalf("%s: %d allow=%q", m, rec.Code, rec.Header().Get("Allow"))
		}
	}
}

func TestServerBadNonce(t *testing.T) {
	h := NewHandler(tmplBinding(), testMock(1))
	for _, q := range []string{"", "?nonce=", "?nonce=xyz", "?nonce=" + strings.Repeat("ab", 8), "?nonce=" + strings.Repeat("ab", 65), "?nonce=" + strings.Repeat("a", 33)} {
		rec := get(t, h, http.MethodGet, "/attestation"+q)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%q: status %d", q, rec.Code)
		}
	}
}

func TestServerNonceEchoAndBinding(t *testing.T) {
	h := NewHandler(tmplBinding(), testMock(1))
	rec := get(t, h, http.MethodGet, "/attestation?nonce="+vecNonce)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content-type %q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("cache-control %q", cc)
	}
	var ev Evidence
	if err := json.Unmarshal(rec.Body.Bytes(), &ev); err != nil {
		t.Fatal(err)
	}
	if ev.Binding.Nonce != vecNonce || ev.Version != 1 || ev.Backend != "mock" {
		t.Fatalf("evidence %+v", ev)
	}
	if !strings.Contains(rec.Body.String(), `"mock_warning": "MOCK ATTESTATION - NOT A TEE`) {
		t.Fatalf("body lacks mock warning: %s", rec.Body)
	}
	// Pinned vector: same binding as TestBindingVectorTLS.
	if ev.ReportData != "9bccca946621fc9cfaabdd9c7120ce6493d9d9475b1d8063c441a2dff464fd78" {
		t.Fatalf("report_data %s", ev.ReportData)
	}
}

func TestServerNonceFreshness(t *testing.T) {
	h := NewHandler(tmplBinding(), testMock(1))
	rd := func(nonce string) string {
		rec := get(t, h, http.MethodGet, "/attestation?nonce="+nonce)
		var ev Evidence
		if err := json.Unmarshal(rec.Body.Bytes(), &ev); err != nil || rec.Code != 200 {
			t.Fatalf("%d %v", rec.Code, err)
		}
		return ev.ReportData + "/" + ev.Mock.Signature
	}
	a, b := rd(strings.Repeat("01", 32)), rd(strings.Repeat("02", 32))
	if a == b || strings.Split(a, "/")[0] == strings.Split(b, "/")[0] {
		t.Fatal("different nonces gave the same report_data")
	}
}

func TestLunarKeyBinding(t *testing.T) {
	var key atomic.Value
	keyd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.RequestURI() != "/v1/lunar-key" {
			t.Errorf("key lookup %s %s", r.Method, r.URL)
		}
		w.Write([]byte(key.Load().(string)))
	}))
	defer keyd.Close()
	m := testMock(1)
	h := NewHandlerWithLunarKey(tmplBinding(), m, keyd.URL+"/v1/lunar-key")
	plain := "/attestation?nonce=" + vecNonce
	wantLegacy := get(t, NewHandler(tmplBinding(), m), http.MethodGet, plain)
	if got := get(t, h, http.MethodGet, plain); got.Code != 200 || got.Body.String() != wantLegacy.Body.String() {
		t.Fatalf("legacy response changed: %s", got.Body)
	}
	for _, suffix := range []string{"&lunar_key=0", "&lunar_key=", "&lunar_key=1&lunar_key=1"} {
		if got := get(t, h, http.MethodGet, plain+suffix); got.Code != http.StatusBadRequest {
			t.Fatalf("%s: status %d", suffix, got.Code)
		}
	}
	if got := get(t, NewHandler(tmplBinding(), m), http.MethodGet, plain+"&lunar_key=1"); got.Code != http.StatusServiceUnavailable {
		t.Fatalf("key requested but unconfigured: status %d", got.Code)
	}
	for _, pub := range []string{strings.Repeat("ab", 32), strings.Repeat("cd", 32) + "\n"} {
		key.Store(pub)
		rec := get(t, h, http.MethodGet, plain+"&lunar_key=1&lunar_pubkey="+vecTLS)
		var ev Evidence
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &ev) != nil {
			t.Fatalf("status %d: %s", rec.Code, rec.Body)
		}
		pub = strings.TrimSuffix(pub, "\n")
		raw, _ := hex.DecodeString(pub)
		sum := sha256.Sum256(raw)
		digest := hex.EncodeToString(sum[:])
		want := `{"lunar_pubkey_sha256":"` + digest + `","manifest_sha256":"` + vecManifest + `","nonce":"` + vecNonce + `","tls_spki_sha256":"` + vecTLS + `"}`
		if ev.LunarPubkey != pub || string(ev.Binding.CanonicalJSON()) != want {
			t.Fatalf("incorrect key or JCS: %s", rec.Body)
		}
		res, err := Verify(t.Context(), &ev, vecOpts(m))
		if err != nil || !res.Verified || res.LunarPubkey != "" {
			t.Fatalf("mock must verify but never output a key: %+v, %v", res, err)
		}
		for _, invalid := range []string{"", vecTLS, strings.ToUpper(pub)} {
			ev.LunarPubkey = invalid
			if res, err := Verify(t.Context(), &ev, vecOpts(m)); err == nil || res.LunarPubkey != "" {
				t.Fatalf("accepted replacement key %q", invalid)
			}
		}
		// Even changing the key, its digest and the outer report_data together
		// cannot transfer an existing attestation to a new key.
		ev.LunarPubkey = vecTLS
		ev.Binding.LunarPubkeySHA256, _ = lunarPubkeySHA256(ev.LunarPubkey)
		rd := ReportData(ev.Binding)
		ev.ReportData = hex.EncodeToString(rd[:])
		if res, err := Verify(t.Context(), &ev, vecOpts(m)); err == nil || failedNames(res) != "mock-signature" {
			t.Fatalf("expected signature failure: %+v", res)
		}
	}
	legacy := mockEvidence(t, m, vecBinding())
	legacy.LunarPubkey = vecTLS
	if _, err := Verify(t.Context(), legacy, vecOpts(m)); err == nil {
		t.Fatal("accepted an unbound key on legacy evidence")
	}
}

func TestLunarKeyUnavailable(t *testing.T) {
	for _, body := range []string{"", "12", strings.Repeat("xx", 32), strings.Repeat("AA", 32),
		strings.Repeat("00", 32), vecTLS + "\nextra", "redirect", "offline"} {
		t.Run(body, func(t *testing.T) {
			keyd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/other":
					t.Error("followed key redirect")
				case body == "redirect":
					http.Redirect(w, r, "/other", http.StatusFound)
				case body == "offline":
					w.WriteHeader(http.StatusServiceUnavailable)
					w.Write([]byte(vecTLS))
				default:
					w.Write([]byte(body))
				}
			}))
			defer keyd.Close()
			h := NewHandlerWithLunarKey(tmplBinding(), testMock(1), keyd.URL)
			if rec := get(t, h, http.MethodGet, "/attestation?nonce="+vecNonce+"&lunar_key=1"); rec.Code != http.StatusBadGateway {
				t.Fatalf("status %d, want 502", rec.Code)
			}
		})
	}
}

type failingBackend struct{}

func (failingBackend) Name() string { return "fail" }
func (failingBackend) Attest(context.Context, [32]byte, *Evidence) error {
	return errors.New("boom")
}

func TestServerBackendError(t *testing.T) {
	h := NewHandler(tmplBinding(), failingBackend{})
	if rec := get(t, h, http.MethodGet, "/attestation?nonce="+vecNonce); rec.Code != http.StatusBadGateway {
		t.Fatalf("status %d", rec.Code)
	}
}

func TestServerUnknownPath(t *testing.T) {
	h := NewHandler(tmplBinding(), testMock(1))
	if rec := get(t, h, http.MethodGet, "/other"); rec.Code != http.StatusNotFound {
		t.Fatalf("status %d", rec.Code)
	}
}
