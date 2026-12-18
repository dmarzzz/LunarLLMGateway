package main

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// tagBackend answers every request with its name and the path it saw.
func tagBackend(t *testing.T, name string) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Backend", name)
		_, _ = io.WriteString(w, name+" "+r.Method+" "+r.URL.RequestURI())
	}))
	t.Cleanup(s.Close)
	return s
}

func hostOf(s *httptest.Server) string { return strings.TrimPrefix(s.URL, "http://") }

type fixture struct {
	cfg      *config
	manifest []byte
	proofs   string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	manifest := []byte(`{"chain_id":31337,"network":"custom"}` + "\n")
	cfgPath := filepath.Join(dir, "lunar.json")
	if err := os.WriteFile(cfgPath, manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	proofs := filepath.Join(dir, "setup")
	if err := os.MkdirAll(proofs, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"request.pk": "REQPK", "withdrawal.pk": "WDPK", "manifest.json": `{"setup_id":"dev"}`,
		"request.vk": "secret-ish", "README.md": "no",
	} {
		if err := os.WriteFile(filepath.Join(proofs, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A file next to the setup dir that traversal must never reach.
	if err := os.WriteFile(filepath.Join(dir, "x"), []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	return &fixture{
		cfg: &config{
			anvil:        hostOf(tagBackend(t, "anvil")),
			serverd:      hostOf(tagBackend(t, "serverd")),
			indexer:      hostOf(tagBackend(t, "indexer")),
			keyd:         hostOf(tagBackend(t, "keyd")),
			attest:       hostOf(tagBackend(t, "attest")),
			staticConfig: cfgPath,
			proofsDir:    proofs,
		},
		manifest: manifest,
		proofs:   proofs,
	}
}

func do(t *testing.T, h http.Handler, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId"}`)
	}
	req := httptest.NewRequest(method, target, body)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestRouting(t *testing.T) {
	f := newFixture(t)
	type route struct {
		method, path string
		code         int
		backend      string // "" when no backend may be reached
	}
	cases := map[string][]route{
		roleRPC: {
			{"POST", "/", 200, "anvil"},
			{"GET", "/", 405, ""},
			{"POST", "/foo", 404, ""},
			{"GET", "/health", 404, ""},
		},
		roleServer: {
			{"GET", "/health", 200, "serverd"},
			{"GET", "/v1/attestation?nonce=ab", 200, "serverd"},
			{"POST", "/v2/openrouter/leases", 200, "serverd"},
			{"POST", "/v2/withdraw/clearance", 200, "serverd"},
			{"GET", "/v1/tree/root", 200, "indexer"},
			{"GET", "/v1/tree/notes/3/path", 200, "indexer"},
			{"GET", "/metrics", 404, ""},
			{"GET", "/v1/dashboard/x", 404, ""},
			{"GET", "/v1/dashboard/", 404, ""},
			{"GET", "/foo", 404, ""},
			{"GET", "/", 404, ""},
			{"GET", "/proofs/request.vk", 404, ""},
			{"GET", "/proofs/README.md", 404, ""},
			{"GET", "/v1/models", 404, ""},
		},
		roleIndexer: {
			{"GET", "/health", 200, "indexer"},
			{"GET", "/v1/tree/snapshot", 200, "indexer"},
			{"GET", "/v2/auth", 404, ""},
			{"GET", "/metrics", 404, ""},
			{"GET", "/foo", 404, ""},
		},
		roleKeyd: {
			{"GET", "/v1/models", 200, "keyd"},
			{"POST", "/v1/chat/completions", 200, "keyd"},
			{"POST", "/v1/keys", 200, "keyd"},
			{"GET", "/v1/keys/abc", 200, "keyd"},
			{"GET", "/chat/model-tickets", 200, "keyd"},
			{"GET", "/chat/pinned-models", 200, "keyd"},
			{"GET", "/healthz", 200, "keyd"},
			{"GET", "/attestation?nonce=00", 200, "attest"},
			{"GET", "/metrics", 404, ""},
			{"GET", "/v1/dashboard/x", 404, ""},
			{"GET", "/foo", 404, ""},
			{"GET", "/v2/auth", 404, ""},
		},
		roleVerifier: {
			{"GET", "/health", 200, ""},
			{"GET", "/foo", 404, ""},
			{"GET", "/metrics", 404, ""},
		},
	}
	for role, routes := range cases {
		h, err := newMux(role, f.cfg)
		if err != nil {
			t.Fatal(err)
		}
		for _, rt := range routes {
			rec := do(t, h, rt.method, rt.path)
			if rec.Code != rt.code {
				t.Errorf("%s %s %s: code %d, want %d", role, rt.method, rt.path, rec.Code, rt.code)
				continue
			}
			got := rec.Header().Get("X-Backend")
			if got != rt.backend {
				t.Errorf("%s %s %s: backend %q, want %q", role, rt.method, rt.path, got, rt.backend)
			}
			if rt.backend != "" {
				want := rt.backend + " " + rt.method + " " + rt.path
				if rec.Body.String() != want {
					t.Errorf("%s %s %s: body %q, want %q", role, rt.method, rt.path, rec.Body.String(), want)
				}
			}
		}
	}
	if _, err := newMux("nope", f.cfg); err == nil {
		t.Error("unknown role accepted")
	}
}

func TestVerifierHealth(t *testing.T) {
	f := newFixture(t)
	h, _ := newMux(roleVerifier, f.cfg)
	rec := do(t, h, "GET", "/health")
	var got map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["status"] != "ok" || got["backend"] != "none" {
		t.Errorf("verifier health %v", got)
	}
}

func TestConfigJSON(t *testing.T) {
	f := newFixture(t)
	h, _ := newMux(roleServer, f.cfg)
	rec := do(t, h, "GET", "/config.json")
	if rec.Code != 200 {
		t.Fatalf("code %d", rec.Code)
	}
	if !bytes.Equal(rec.Body.Bytes(), f.manifest) {
		t.Errorf("body %q, want %q", rec.Body.String(), f.manifest)
	}
	for k, v := range map[string]string{
		"Cache-Control":               "no-store",
		"Access-Control-Allow-Origin": "*",
		"Content-Type":                "application/json",
	} {
		if got := rec.Header().Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	// A rewritten manifest is served without a restart.
	updated := []byte(`{"chain_id":31337,"network":"custom","v":2}`)
	if err := os.WriteFile(f.cfg.staticConfig, updated, 0o644); err != nil {
		t.Fatal(err)
	}
	if rec := do(t, h, "GET", "/config.json"); !bytes.Equal(rec.Body.Bytes(), updated) {
		t.Errorf("stale config served: %q", rec.Body.String())
	}
	if rec := do(t, h, "POST", "/config.json"); rec.Code != 405 {
		t.Errorf("POST /config.json: %d", rec.Code)
	}
}

func TestProofs(t *testing.T) {
	f := newFixture(t)
	h, _ := newMux(roleServer, f.cfg)
	for name, want := range map[string]string{
		"manifest.json": `{"setup_id":"dev"}`, "request.pk": "REQPK", "withdrawal.pk": "WDPK",
	} {
		rec := do(t, h, "GET", "/proofs/"+name)
		if rec.Code != 200 || rec.Body.String() != want {
			t.Errorf("/proofs/%s: %d %q", name, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
			t.Errorf("/proofs/%s: no CORS header", name)
		}
	}
	if ct := do(t, h, "GET", "/proofs/manifest.json").Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("manifest.json content type %q", ct)
	}
	for _, p := range []string{"/proofs/../x", "/proofs/%2e%2e/x", "/proofs/./manifest.json",
		"/proofs/..%2fx", "/proofs//manifest.json", "/x", "/proofs/"} {
		req := httptest.NewRequest("GET", "http://edge"+p, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code == 200 || strings.Contains(rec.Body.String(), "outside") {
			t.Errorf("%s: code %d body %q", p, rec.Code, rec.Body.String())
		}
	}
}

func TestBackendDownLogsNoRequestDetails(t *testing.T) {
	f := newFixture(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := ln.Addr().String()
	ln.Close()
	f.cfg.serverd = dead
	var buf bytes.Buffer
	f.cfg.errorLog = log.New(fixedWriter{&buf}, "", 0)
	h, _ := newMux(roleServer, f.cfg)
	rec := do(t, h, "POST", "/v2/auth?secret_query=1")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("code %d", rec.Code)
	}
	if s := buf.String(); strings.Contains(s, "secret_query") || strings.Contains(s, "/v2") || strings.Contains(s, dead) {
		t.Errorf("error log leaks request details: %q", s)
	}
	if !strings.Contains(buf.String(), "backend unavailable") {
		t.Errorf("error log %q", buf.String())
	}
}

func TestFixedWriter(t *testing.T) {
	var buf bytes.Buffer
	l := newErrorLog(&buf)
	l.Printf("http: TLS handshake error from 127.0.0.1:5555: EOF")
	l.Printf("http: something about /v2/auth?x=1")
	if s := buf.String(); strings.Contains(s, "127.0.0.1") || strings.Contains(s, "/v2") {
		t.Errorf("leak: %q", s)
	}
}

func TestSSEFlush(t *testing.T) {
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
		_, _ = io.WriteString(w, "data: two\n\n")
	}))
	defer backend.Close()
	f := newFixture(t)
	f.cfg.keyd = hostOf(backend)
	h, _ := newMux(roleKeyd, f.cfg)
	edge := httptest.NewServer(h)
	defer edge.Close()

	resp, err := http.Post(edge.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	done := make(chan string, 1)
	go func() {
		line, _ := br.ReadString('\n')
		done <- line
	}()
	select {
	case line := <-done:
		if line != "data: one\n" {
			t.Fatalf("first chunk %q", line)
		}
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("first chunk was buffered until the second")
	}
	close(release)
	rest, _ := io.ReadAll(br)
	if !strings.Contains(string(rest), "data: two") {
		t.Errorf("second chunk missing: %q", rest)
	}
}

// TestStreamedPostIsWhole repeats keyd's case over kept-alive connections: the
// backend reads the whole request, then streams. One round seldom shows a race.
func TestStreamedPostIsWhole(t *testing.T) {
	const want = "data: one\n\ndata: two\n\n"
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, "data: two\n\n")
	}))
	defer backend.Close()
	f := newFixture(t)
	f.cfg.keyd = hostOf(backend)
	h, _ := newMux(roleKeyd, f.cfg)
	edge := httptest.NewServer(h)
	defer edge.Close()
	for i := 0; i < 2000; i++ {
		resp, err := edge.Client().Post(edge.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatalf("round %d: %v", i, err)
		}
		got, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || string(got) != want {
			t.Fatalf("round %d: %q, %v", i, got, err)
		}
	}
}

// TestEarlyReplyToUnreadBody: a backend that refuses a large upload without
// reading it neither blocks the edge nor spoils the next request.
func TestEarlyReplyToUnreadBody(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > 1<<20 {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		_, _ = io.Copy(w, r.Body)
	}))
	defer backend.Close()
	f := newFixture(t)
	f.cfg.keyd = hostOf(backend)
	h, _ := newMux(roleKeyd, f.cfg)
	edge := httptest.NewServer(h)
	defer edge.Close()
	client := edge.Client()
	client.Timeout = 10 * time.Second
	for i := 0; i < 20; i++ {
		// The edge may close the connection under the upload, which the client
		// can see as a write error; only a hang or a wrong status is a fault.
		resp, err := client.Post(edge.URL+"/v1/chat/completions", "application/json", bytes.NewReader(make([]byte, 8<<20)))
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusRequestEntityTooLarge && resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("round %d: status %d", i, resp.StatusCode)
			}
		} else if os.IsTimeout(err) {
			t.Fatalf("round %d: %v", i, err)
		}
		resp, err = client.Post(edge.URL+"/v1/chat/completions", "application/json", strings.NewReader("next"))
		if err != nil {
			t.Fatalf("round %d, next request: %v", i, err)
		}
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(got) != "next" {
			t.Fatalf("round %d, next request: %q", i, got)
		}
	}
}

// selfSigned returns a certificate for 127.0.0.1 and a pool trusting it.
func selfSigned(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "edge test"},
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
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(certPEM)
	return cert, pool
}

func TestTLSListener(t *testing.T) {
	f := newFixture(t)
	cert, pool := selfSigned(t)
	h, err := newMux(roleServer, f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := newServer(h, newTLSConfig(cert), newErrorLog(io.Discard))
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	defer srv.Close()

	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
	resp, err := client.Get("https://" + ln.Addr().String() + "/config.json")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !bytes.Equal(body, f.manifest) || resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("https /config.json: %d %q %v", resp.StatusCode, body, resp.Header)
	}

	// TLS 1.1 is refused.
	old := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs: pool, MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11,
	}}}
	if resp, err := old.Get("https://" + ln.Addr().String() + "/config.json"); err == nil {
		resp.Body.Close()
		t.Error("TLS 1.1 accepted")
	}
	// An untrusting client fails the handshake.
	if resp, err := http.Get("https://" + ln.Addr().String() + "/config.json"); err == nil {
		resp.Body.Close()
		t.Error("untrusted certificate accepted")
	}
}
