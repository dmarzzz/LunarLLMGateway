package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/dmarzzz/LunarLLMGateway/internal/attest"
)

// proxiedHost never resolves (RFC 6761): it is reachable only through the
// recording proxy, so a direct dial, or a DNS lookup, fails the run.
const proxiedHost = "gw.lunar.invalid"

const helperEnv = "LUNAR_VERIFY_TEST_MAIN"

// TestMain lets the test binary act as lunar-verify: net/http reads the proxy
// variables once per process, so each proxy setup needs its own process.
func TestMain(m *testing.M) {
	if os.Getenv(helperEnv) != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

// runProcess runs lunar-verify as a child with only the given proxy variables.
func runProcess(t *testing.T, env []string, args ...string) (int, string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); !strings.HasSuffix(strings.ToUpper(name), "_PROXY") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(append(cmd.Env, helperEnv+"=1"), env...)
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatal(err)
	}
	t.Logf("exit %d\n%s", cmd.ProcessState.ExitCode(), out)
	return cmd.ProcessState.ExitCode(), string(out)
}

// recordingProxy is a SOCKS5 and HTTP CONNECT proxy. It records every
// requested host:port and connects it to the route's address.
type recordingProxy struct {
	addr   string
	routes map[string]string
	mu     sync.Mutex
	seen   []string
}

func newRecordingProxy(t *testing.T, routes map[string]string) *recordingProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	p := &recordingProxy{addr: ln.Addr().String(), routes: routes}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(c)
		}
	}()
	return p
}

func (p *recordingProxy) targets() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.seen)
}

func (p *recordingProxy) serve(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	first, err := br.Peek(1)
	if err != nil {
		return
	}
	var target, reply string
	if first[0] == 5 {
		target, reply = socksTarget(br, c), "\x05\x00\x00\x01\x00\x00\x00\x00\x00\x00"
	} else if req, err := http.ReadRequest(br); err == nil && req.Method == http.MethodConnect {
		target, reply = req.Host, "HTTP/1.1 200 OK\r\n\r\n"
	}
	p.mu.Lock()
	p.seen = append(p.seen, target)
	p.mu.Unlock()
	up, err := net.Dial("tcp", p.routes[target])
	if p.routes[target] == "" || err != nil {
		return
	}
	defer up.Close()
	io.WriteString(c, reply)
	go func() {
		io.Copy(up, br)
		up.(*net.TCPConn).CloseWrite()
	}()
	io.Copy(c, up)
}

// socksTarget does the no-auth SOCKS5 handshake. A client that resolved the
// name itself would send an IP address; that is recorded as such.
func socksTarget(br *bufio.Reader, c net.Conn) string {
	head := make([]byte, 2)
	if _, err := io.ReadFull(br, head); err != nil {
		return ""
	}
	if _, err := io.CopyN(io.Discard, br, int64(head[1])); err != nil {
		return ""
	}
	c.Write([]byte{5, 0})
	req := make([]byte, 5) // version, command, reserved, address type, length
	if _, err := io.ReadFull(br, req); err != nil || req[3] != 3 {
		return "not a host name"
	}
	rest := make([]byte, int(req[4])+2)
	if _, err := io.ReadFull(br, rest); err != nil {
		return ""
	}
	n := len(rest) - 2
	return net.JoinHostPort(string(rest[:n]), strconv.Itoa(int(binary.BigEndian.Uint16(rest[n:]))))
}

func TestProxyCoversEveryConnection(t *testing.T) {
	e := newEnv(t)
	gw := e.gateway(t, e.cert.spki, nil).Listener.Addr().String()
	endpoint := tlsServer(t, e.cert, http.NotFoundHandler()).Listener.Addr().String()
	const ep = proxiedHost + ":8443"
	routes := map[string]string{proxiedHost + ":443": gw, ep: endpoint}
	base := []string{"--url", "https://" + proxiedHost, "--manifest", e.manifest, "--ca", e.ca, "--mock-pubkey", e.pubHex}
	for _, scheme := range []string{"socks5", "http"} {
		t.Run(scheme, func(t *testing.T) {
			p := newRecordingProxy(t, routes)
			env := []string{"HTTPS_PROXY=" + scheme + "://" + p.addr}
			code, out := runProcess(t, env, append(base, "--spki-pin", e.cert.spki)...)
			if code != exitOK || !strings.Contains(out, "PASS tls-endpoint") {
				t.Fatalf("exit %d", code)
			}
			if got := p.targets(); !slices.Equal(got, []string{proxiedHost + ":443"}) {
				t.Fatalf("proxy saw %q", got)
			}
		})
		t.Run(scheme+" with --endpoint", func(t *testing.T) {
			p := newRecordingProxy(t, routes)
			env := []string{"HTTPS_PROXY=" + scheme + "://" + p.addr}
			code, _ := runProcess(t, env, append(base, "--endpoint", ep)...)
			if got := p.targets(); code != exitOK || !slices.Equal(got, []string{proxiedHost + ":443", ep}) {
				t.Fatalf("exit %d, proxy saw %q", code, got)
			}
		})
	}
}

// A proxy that does not cover a connection must stop it, not be bypassed.
func TestProxyFailsClosed(t *testing.T) {
	e := newEnv(t)
	plain := attest.NewHandler(e.template(e.cert.spki), &attest.MockBackend{Priv: e.priv})
	p := newRecordingProxy(t, nil)
	common := []string{"--manifest", e.manifest, "--ca", e.ca, "--mock-pubkey", e.pubHex}
	const refused = "refusing a direct connection to " + proxiedHost
	t.Run("ALL_PROXY only", func(t *testing.T) {
		code, out := runProcess(t, []string{"ALL_PROXY=socks5://" + p.addr}, append(common, "--url", "https://"+proxiedHost)...)
		if code != exitFail || !strings.Contains(out, refused) {
			t.Fatalf("exit %d", code)
		}
	})
	t.Run("HTTP_PROXY does not cover the endpoint", func(t *testing.T) {
		srv := newPlainServer(t, plain)
		code, out := runProcess(t, []string{"http_proxy=http://" + p.addr}, append(common, "--url", srv, "--endpoint", proxiedHost+":443")...)
		if code != exitFail || !strings.Contains(out, "FAIL tls-endpoint") || !strings.Contains(out, refused) {
			t.Fatalf("exit %d", code)
		}
	})
	t.Run("NO_PROXY is the user's choice", func(t *testing.T) {
		code, out := runProcess(t, []string{"HTTPS_PROXY=socks5://" + p.addr, "NO_PROXY=" + proxiedHost}, append(common, "--url", "https://"+proxiedHost)...)
		if code != exitFail || strings.Contains(out, "refusing") {
			t.Fatalf("exit %d", code)
		}
	})
	if got := p.targets(); len(got) != 0 {
		t.Fatalf("proxy saw %q", got)
	}
}

func newPlainServer(t *testing.T, h http.Handler) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return "http://" + ln.Addr().String()
}

// The TLS key now comes from the evidence's own connection, so a redirect to
// the genuine gateway must not lend its key to the host under test.
func TestRedirectRefused(t *testing.T) {
	e := newEnv(t)
	genuine := e.gateway(t, e.cert.spki, nil)
	relay := tlsServer(t, e.cert, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, genuine.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	code, out := runVerify(t, "--url", relay.URL, "--manifest", e.manifest, "--ca", e.ca, "--mock-pubkey", e.pubHex)
	expectFail(t, code, out, "fetch attestation: HTTP 302")
}

func TestOnionHost(t *testing.T) {
	e := newEnv(t)
	address := func(b byte) (string, string) {
		pub := bytes.Repeat([]byte{b}, 32)
		addr, err := attest.OnionAddress(pub)
		if err != nil {
			t.Fatal(err)
		}
		file := e.dir + "/onion-" + strconv.Itoa(int(b))
		if err := os.WriteFile(file, pub, 0o644); err != nil {
			t.Fatal(err)
		}
		return addr, file
	}
	genuine, keyFile := address(7)
	relay, otherKey := address(9)
	pub := bytes.Repeat([]byte{7}, 32)
	tmpl := e.template("")
	tmpl.OnionPubkeySHA256, _ = attest.OnionPubkeySHA256(pub)
	srv := newPlainServer(t, attest.NewHandler(tmpl, &attest.MockBackend{Priv: e.priv}))
	u, _ := url.Parse(srv)
	// Both onions answer with the genuine service's evidence.
	p := newRecordingProxy(t, map[string]string{genuine + ":80": u.Host, relay + ":80": u.Host})
	run := func(t *testing.T, base, key string) (int, string) {
		return runProcess(t, []string{"HTTP_PROXY=socks5://" + p.addr}, "--url", base, "--onion-pubkey", key,
			"--manifest", e.manifest, "--mock-pubkey", e.pubHex)
	}
	t.Run("genuine", func(t *testing.T) {
		if code, out := run(t, "http://"+genuine, keyFile); code != exitOK || !strings.Contains(out, "RESULT: "+attest.StatusMockVerified) {
			t.Fatalf("exit %d", code)
		}
	})
	t.Run("relay onion", func(t *testing.T) {
		code, out := run(t, "http://"+relay, keyFile)
		expectFail(t, code, out, "endpoint-key")
	})
	t.Run("another onion's key", func(t *testing.T) {
		code, out := run(t, "http://"+genuine, otherKey)
		expectFail(t, code, out, "endpoint-key")
		// scripts/e2e-tor.sh relies on this being the only failed line.
		if n := strings.Count("\n"+out, "\nFAIL "); n != 1 {
			t.Fatalf("%d failed checks", n)
		}
	})
	t.Run("not an onion", func(t *testing.T) {
		code, out := run(t, srv, keyFile)
		if code != exitManual || strings.Contains(out, "RESULT: "+attest.StatusMockVerified) ||
			!strings.Contains(out, "RESULT: "+attest.StatusHostUnbound) || !strings.Contains(out, genuine) || !strings.Contains(out, mockBanner) {
			t.Fatalf("exit %d", code)
		}
	})
	t.Run("usage", func(t *testing.T) {
		if code, _ := run(t, "http://abc.onion", keyFile); code != exitUsage {
			t.Fatalf("malformed onion: exit %d", code)
		}
		if code, _ := runVerify(t, "--url", srv, "--onion-pubkey", keyFile, "--endpoint", "127.0.0.1:1", "--manifest", e.manifest); code != exitUsage {
			t.Fatalf("--endpoint in onion mode: exit %d", code)
		}
	})
}
