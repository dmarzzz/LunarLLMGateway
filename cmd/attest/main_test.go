package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dmarzzz/LunarLLMGateway/internal/attest"
)

type fixture struct {
	dir, manifest, cert, onion, key string
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	dir := t.TempDir()
	f := fixture{
		dir:      dir,
		manifest: filepath.Join(dir, "lunar.json"),
		cert:     filepath.Join(dir, "gw.pem"),
		onion:    filepath.Join(dir, "hs_ed25519_public_key"),
		key:      filepath.Join(dir, "run", "attest", "mock.key"),
	}
	must(t, os.WriteFile(f.manifest, []byte(`{"network":"lunar"}`), 0o644))
	must(t, os.WriteFile(f.onion, bytes.Repeat([]byte{9}, 32), 0o600))
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "gw"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	must(t, err)
	must(t, os.WriteFile(f.cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644))
	return f
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestMockRunServesVerifiableEvidence(t *testing.T) {
	f := newFixture(t)
	var out bytes.Buffer
	cfg, err := setup([]string{"--backend", "mock", "--manifest", f.manifest, "--tls-cert", f.cert, "--mock-key", f.key}, &out)
	must(t, err)
	if !strings.Contains(out.String(), "MOCK BACKEND") {
		t.Fatalf("startup output lacks MOCK BACKEND:\n%s", out.String())
	}
	var pubHex string
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.HasPrefix(line, "mock pubkey") {
			pubHex = strings.TrimSpace(line[strings.LastIndex(line, " "):])
		}
	}
	pub, err := hex.DecodeString(pubHex)
	if err != nil || len(pub) != 32 {
		t.Fatalf("pubkey %q", pubHex)
	}
	if st, err := os.Stat(f.key); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("mock key not created 0600: %v", err)
	}

	srv := httptest.NewServer(cfg.handler)
	defer srv.Close()
	nonce := strings.Repeat("ab", 32)
	resp, err := http.Get(srv.URL + "/attestation?nonce=" + nonce)
	must(t, err)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	var ev attest.Evidence
	must(t, json.NewDecoder(resp.Body).Decode(&ev))
	if ev.Backend != "mock" || ev.MockWarning != attest.MockWarningText {
		t.Fatalf("evidence not labelled mock: %+v", ev)
	}
	man, _ := attest.HashFile(f.manifest)
	spki, _ := attest.SPKIFromPEMFile(f.cert)
	res, err := attest.Verify(context.Background(), &ev, attest.VerifyOptions{
		ExpectedNonce: nonce, ManifestSHA256: man, TLSSPKISHA256: spki, MockPubkey: ed25519.PublicKey(pub),
	})
	if err != nil || !res.Verified {
		t.Fatalf("verify: %v %+v", err, res.Checks)
	}
}

func TestMockRunOnion(t *testing.T) {
	f := newFixture(t)
	var out bytes.Buffer
	_, err := setup([]string{"--manifest", f.manifest, "--onion-pubkey", f.onion, "--mock-key", f.key}, &out)
	must(t, err)
	if !strings.Contains(out.String(), "onion_pubkey_sha256:") {
		t.Fatalf("output %s", out.String())
	}
}

func TestRunListensAndShutsDown(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"--listen", "127.0.0.1:0", "--manifest", f.manifest, "--tls-cert", f.cert, "--mock-key", f.key}, &bytes.Buffer{})
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		must(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("run did not stop")
	}
}

func TestFlagValidation(t *testing.T) {
	f := newFixture(t)
	cases := map[string][]string{
		"neither endpoint key": {"--manifest", f.manifest, "--mock-key", f.key},
		"both endpoint keys":   {"--manifest", f.manifest, "--tls-cert", f.cert, "--onion-pubkey", f.onion, "--mock-key", f.key},
		"unknown backend":      {"--backend", "sgx", "--manifest", f.manifest, "--tls-cert", f.cert, "--mock-key", f.key},
		"missing manifest":     {"--tls-cert", f.cert, "--mock-key", f.key},
		"unreadable manifest":  {"--manifest", filepath.Join(f.dir, "nope"), "--tls-cert", f.cert, "--mock-key", f.key},
		"bad cert":             {"--manifest", f.manifest, "--tls-cert", f.manifest, "--mock-key", f.key},
		"bad onion key":        {"--manifest", f.manifest, "--onion-pubkey", f.manifest, "--mock-key", f.key},
		"stray argument":       {"--manifest", f.manifest, "--tls-cert", f.cert, "--mock-key", f.key, "extra"},
	}
	for name, args := range cases {
		if _, err := setup(args, &bytes.Buffer{}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestDstackSetup(t *testing.T) {
	f := newFixture(t)
	var out bytes.Buffer
	cfg, err := setup([]string{"--backend", "dstack", "--dstack-sock", filepath.Join(f.dir, "none.sock"), "--manifest", f.manifest, "--tls-cert", f.cert}, &out)
	must(t, err)
	if strings.Contains(out.String(), "MOCK") {
		t.Fatalf("dstack output mentions mock: %s", out.String())
	}
	rec := httptest.NewRecorder()
	cfg.handler.ServeHTTP(rec, httptest.NewRequest("GET", "/attestation?nonce="+strings.Repeat("ab", 32), nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("missing socket: status %d", rec.Code)
	}
}

func TestLunarKeyURL(t *testing.T) {
	f := newFixture(t)
	args := []string{"--backend", "dstack", "--manifest", f.manifest, "--tls-cert", f.cert}
	for _, u := range []string{"", "http://other:18722/v1/lunar-key", "http://keyd:18722/v1/lunar-key?override=1"} {
		t.Setenv("LUNAR_KEY_URL", u)
		if _, err := setup(args, &bytes.Buffer{}); err == nil {
			t.Fatalf("accepted noncanonical key source %q", u)
		}
	}
	t.Setenv("LUNAR_KEY_URL", "http://keyd:18722/v1/lunar-key")
	_, err := setup(args, &bytes.Buffer{})
	must(t, err)
}
