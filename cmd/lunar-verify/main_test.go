package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dmarzzz/LunarLLMGateway/internal/attest"
)

const manifestBody = `{"network":"lunar","inference_base_url":"https://127.0.0.1/v1"}`

type testCert struct {
	tls  tls.Certificate
	pem  []byte
	spki string
}

// newCert makes a self-signed CA-capable certificate valid for 127.0.0.1.
func newCert(t *testing.T) testCert {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "lunar-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return testCert{
		tls:  tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key},
		pem:  pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		spki: attest.SPKISHA256(cert),
	}
}

// tlsServer starts an HTTPS server with the given cert and handler.
func tlsServer(t *testing.T, c testCert, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{c.tls}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

type env struct {
	dir      string
	manifest string
	ca       string
	pubHex   string
	priv     ed25519.PrivateKey
	cert     testCert
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	e := &env{dir: dir, manifest: filepath.Join(dir, "lunar.json"), ca: filepath.Join(dir, "ca.pem"), cert: newCert(t)}
	if err := os.WriteFile(e.manifest, []byte(manifestBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.ca, e.cert.pem, 0o644); err != nil {
		t.Fatal(err)
	}
	e.priv = ed25519.NewKeyFromSeed(bytes.Repeat([]byte{3}, 32))
	e.pubHex = hex.EncodeToString(e.priv.Public().(ed25519.PublicKey))
	return e
}

func (e *env) template(spki string) attest.Binding {
	sum := sha256.Sum256([]byte(manifestBody))
	return attest.Binding{ManifestSHA256: hex.EncodeToString(sum[:]), TLSSPKISHA256: spki}
}

// gateway serves the attest handler (mock backend) on the env's TLS cert,
// bound to spki, optionally wrapped.
func (e *env) gateway(t *testing.T, spki string, wrap func(http.Handler) http.Handler) *httptest.Server {
	h := attest.NewHandler(e.template(spki), &attest.MockBackend{Priv: e.priv})
	if wrap != nil {
		h = wrap(h)
	}
	return tlsServer(t, e.cert, h)
}

func runVerify(t *testing.T, args ...string) (int, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(context.Background(), args, &out, &errb)
	t.Logf("exit %d\nstdout:\n%s\nstderr:\n%s", code, out.String(), errb.String())
	return code, out.String() + errb.String()
}

func TestMockHappyPath(t *testing.T) {
	e := newEnv(t)
	srv := e.gateway(t, e.cert.spki, nil)
	code, out := runVerify(t, "--url", srv.URL, "--manifest", e.manifest, "--ca", e.ca, "--mock-pubkey", e.pubHex, "--spki-pin", e.cert.spki)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if strings.Count(out, mockBanner) < 2 || !strings.HasPrefix(out, mockBanner) || !strings.Contains(out, "MOCK ATTESTATION - NOT A TEE") {
		t.Fatalf("mock banner missing:\n%s", out)
	}
	if !strings.Contains(out, attest.MockWarningText) || strings.Contains(out, "FAIL") {
		t.Fatalf("output:\n%s", out)
	}
	if !strings.HasSuffix(strings.TrimSpace(out), mockBanner) {
		t.Fatalf("banner not at end:\n%s", out)
	}
}

func TestMockPubkeyFromFile(t *testing.T) {
	e := newEnv(t)
	srv := e.gateway(t, e.cert.spki, nil)
	pf := filepath.Join(e.dir, "mock.pub")
	os.WriteFile(pf, []byte(e.pubHex+"\n"), 0o644)
	if code, _ := runVerify(t, "--url", srv.URL, "--manifest", e.manifest, "--ca", e.ca, "--mock-pubkey", pf); code != 0 {
		t.Fatalf("exit %d", code)
	}
}

func expectFail(t *testing.T, code int, out, check string) {
	t.Helper()
	if code != exitFail {
		t.Fatalf("exit %d, want %d", code, exitFail)
	}
	if !strings.Contains(out, "FAIL") || !strings.Contains(out, "RESULT: FAILED") {
		t.Fatalf("no FAIL in output:\n%s", out)
	}
	if check != "" && !strings.Contains(out, "FAIL "+check) {
		t.Fatalf("check %q did not fail:\n%s", check, out)
	}
}

func TestTamperManifest(t *testing.T) {
	e := newEnv(t)
	srv := e.gateway(t, e.cert.spki, nil)
	bad := []byte(manifestBody)
	bad[len(bad)-2] ^= 1
	tampered := filepath.Join(e.dir, "tampered.json")
	os.WriteFile(tampered, bad, 0o644)
	code, out := runVerify(t, "--url", srv.URL, "--manifest", tampered, "--ca", e.ca, "--mock-pubkey", e.pubHex)
	expectFail(t, code, out, "manifest")
	if !strings.Contains(out, mockBanner) {
		t.Fatalf("mock banner missing on failure:\n%s", out)
	}
}

func TestTamperNonce(t *testing.T) {
	e := newEnv(t)
	// The server answers with evidence for a different nonce. It is correctly
	// signed by the same key over a self-consistent binding, so only the
	// nonce check can catch the replay.
	srv := e.gateway(t, e.cert.spki, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r2 := r.Clone(r.Context())
			q := url.Values{"nonce": {strings.Repeat("5a", 32)}}
			r2.URL.RawQuery = q.Encode()
			h.ServeHTTP(w, r2)
		})
	})
	code, out := runVerify(t, "--url", srv.URL, "--manifest", e.manifest, "--ca", e.ca, "--mock-pubkey", e.pubHex)
	expectFail(t, code, out, "nonce")
	for _, ok := range []string{"PASS report-data", "PASS mock-signature", "PASS manifest", "PASS endpoint-key"} {
		if !strings.Contains(out, ok) {
			t.Fatalf("expected %q (only the nonce should fail):\n%s", ok, out)
		}
	}
}

func TestTamperTLSKeyBoundToOtherCert(t *testing.T) {
	e := newEnv(t)
	other := newCert(t)
	srv := e.gateway(t, other.spki, nil)
	code, out := runVerify(t, "--url", srv.URL, "--manifest", e.manifest, "--ca", e.ca, "--mock-pubkey", e.pubHex)
	expectFail(t, code, out, "endpoint-key")
}

func TestTamperTLSEndpointPresentsOtherKey(t *testing.T) {
	e := newEnv(t)
	srv := e.gateway(t, e.cert.spki, nil)
	// A second TLS server with a different key, trusted by the same CA file:
	// evidence fetched from the first does not vouch for the second.
	other := newCert(t)
	srv2 := tlsServer(t, other, http.NotFoundHandler())
	both := filepath.Join(e.dir, "both.pem")
	os.WriteFile(both, append(append([]byte{}, e.cert.pem...), other.pem...), 0o644)
	code, out := runVerify(t, "--url", srv.URL, "--endpoint", srv2.Listener.Addr().String(), "--manifest", e.manifest, "--ca", both, "--mock-pubkey", e.pubHex)
	expectFail(t, code, out, "endpoint-key")
}

func TestTamperSPKIPin(t *testing.T) {
	e := newEnv(t)
	srv := e.gateway(t, e.cert.spki, nil)
	code, out := runVerify(t, "--url", srv.URL, "--manifest", e.manifest, "--ca", e.ca, "--mock-pubkey", e.pubHex, "--spki-pin", strings.Repeat("00", 32))
	expectFail(t, code, out, "spki-pin")
}

func TestTamperUntrustedTLS(t *testing.T) {
	e := newEnv(t)
	srv := e.gateway(t, e.cert.spki, nil)
	other := newCert(t)
	ca := filepath.Join(e.dir, "other.pem")
	os.WriteFile(ca, other.pem, 0o644)
	code, out := runVerify(t, "--url", srv.URL, "--manifest", e.manifest, "--ca", ca, "--mock-pubkey", e.pubHex)
	expectFail(t, code, out, "")
}

func TestTamperMockWrongPubkey(t *testing.T) {
	e := newEnv(t)
	srv := e.gateway(t, e.cert.spki, nil)
	wrong := hex.EncodeToString(ed25519.NewKeyFromSeed(bytes.Repeat([]byte{4}, 32)).Public().(ed25519.PublicKey))
	code, out := runVerify(t, "--url", srv.URL, "--manifest", e.manifest, "--ca", e.ca, "--mock-pubkey", wrong)
	expectFail(t, code, out, "mock-pubkey-pin")
}

func TestTamperMockMissingPubkey(t *testing.T) {
	e := newEnv(t)
	srv := e.gateway(t, e.cert.spki, nil)
	code, out := runVerify(t, "--url", srv.URL, "--manifest", e.manifest, "--ca", e.ca)
	expectFail(t, code, out, "mock-pubkey-pin")
	if !strings.Contains(out, mockBanner) {
		t.Fatalf("mock banner missing:\n%s", out)
	}
}

func TestTamperMockSignatureForgedKey(t *testing.T) {
	e := newEnv(t)
	// The server signs with a different key and advertises it in the evidence.
	forger := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{8}, 32))
	h := attest.NewHandler(e.template(e.cert.spki), &attest.MockBackend{Priv: forger})
	srv := tlsServer(t, e.cert, h)
	code, out := runVerify(t, "--url", srv.URL, "--manifest", e.manifest, "--ca", e.ca, "--mock-pubkey", e.pubHex)
	expectFail(t, code, out, "mock-pubkey-pin")
}

func TestUsageErrors(t *testing.T) {
	e := newEnv(t)
	cases := map[string][]string{
		"no manifest":      {"--url", "https://127.0.0.1:1"},
		"no url":           {"--manifest", e.manifest},
		"bad url":          {"--url", "ftp://x", "--manifest", e.manifest},
		"http no endpoint": {"--url", "http://127.0.0.1:1", "--manifest", e.manifest},
		"bad mock pubkey":  {"--url", "https://127.0.0.1:1", "--manifest", e.manifest, "--mock-pubkey", "abcd"},
		"bad flag":         {"--nope"},
		"missing ca":       {"--url", "https://127.0.0.1:1", "--manifest", e.manifest, "--ca", filepath.Join(e.dir, "nope.pem")},
	}
	for name, args := range cases {
		if code, _ := runVerify(t, args...); code != exitUsage {
			t.Errorf("%s: exit %d, want %d", name, code, exitUsage)
		}
	}
}

// fakeDstackClient answers the guest agent API over plain HTTP; the backend's
// client dials it regardless of the http://dstack authority.
func fakeDstackClient(t *testing.T, composeHash string) *http.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/Attest":
			var req struct {
				ReportData string `json:"report_data"`
			}
			json.NewDecoder(r.Body).Decode(&req)
			json.NewEncoder(w).Encode(map[string]string{"attestation": "00" + req.ReportData})
		case "/v1/Info":
			json.NewEncoder(w).Encode(map[string]any{"app_id": "a", "instance_id": "i", "compose_hash": composeHash, "tcb_info": "{}"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	addr := srv.Listener.Addr().String()
	return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}}}
}

func TestDstackManualExit3(t *testing.T) {
	e := newEnv(t)
	compose := strings.Repeat("c0", 32)
	be := &attest.DstackBackend{Client: fakeDstackClient(t, compose)}
	srv := tlsServer(t, e.cert, attest.NewHandler(e.template(e.cert.spki), be))
	code, out := runVerify(t, "--url", srv.URL, "--manifest", e.manifest, "--ca", e.ca)
	if code != exitManual {
		t.Fatalf("exit %d, want %d", code, exitManual)
	}
	if strings.Contains(out, "MOCK") || !strings.Contains(out, attest.StatusManualRequired) || !strings.Contains(out, "compose_hash: "+compose) {
		t.Fatalf("output:\n%s", out)
	}
}

func TestDstackWithVerifier(t *testing.T) {
	e := newEnv(t)
	be := &attest.DstackBackend{Client: fakeDstackClient(t, strings.Repeat("c0", 32))}
	srv := tlsServer(t, e.cert, attest.NewHandler(e.template(e.cert.spki), be))
	verifier := func(valid bool) string {
		v := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Attestation string `json:"attestation"`
			}
			json.NewDecoder(r.Body).Decode(&req)
			json.NewEncoder(w).Encode(map[string]any{"is_valid": valid, "details": map[string]string{"report_data": strings.TrimPrefix(req.Attestation, "00")}})
		}))
		t.Cleanup(v.Close)
		return v.URL
	}
	if code, _ := runVerify(t, "--url", srv.URL, "--manifest", e.manifest, "--ca", e.ca, "--verifier-url", verifier(true)); code != exitOK {
		t.Fatalf("valid quote: exit %d", code)
	}
	code, out := runVerify(t, "--url", srv.URL, "--manifest", e.manifest, "--ca", e.ca, "--verifier-url", verifier(false))
	expectFail(t, code, out, "dstack-verifier")
}
