package attest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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
