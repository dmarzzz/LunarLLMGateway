// Command lunar-verify checks a LunarLLMGateway deployment's attestation:
// it sends a fresh nonce to the attest service, then checks that the evidence
// binds that nonce, the local copy of the deployment manifest and the TLS key
// the endpoint actually presents (or the expected onion key), and that the
// quote (dstack) or mock signature (mock) covers that binding. For dstack it
// also requires the quote's compose hash to equal the published release's: the
// binding is only a claim made by the code in the CVM, the compose hash says
// which code that is.
//
//	lunar-verify --url https://gw.example:18743 --manifest lunar.json \
//	    --verifier-url http://localhost:8080 --compose-hash <published sha256>
//
// Exit codes: 0 all checks passed, 1 a check failed, 2 usage error,
// 3 dstack evidence is consistent but not verified: the quote needs manual
// verification, or no compose hash was pinned so the code identity is unknown.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/dmarzzz/LunarLLMGateway/internal/attest"
)

const (
	exitOK     = 0
	exitFail   = 1
	exitUsage  = 2
	exitManual = 3
)

const mockBanner = "#### MOCK ATTESTATION - NOT A TEE ####"

func main() {
	ctx := context.Background()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

type usageError struct{ error }

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("lunar-verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseURL := fs.String("url", "", "base URL of the attest service (required)")
	endpoint := fs.String("endpoint", "", "TLS host:port whose SPKI must be bound (default: the --url host when https)")
	manifest := fs.String("manifest", "", "local copy of the deployment manifest (required)")
	caFile := fs.String("ca", "", "PEM CA bundle for TLS (default: system roots)")
	spkiPin := fs.String("spki-pin", "", "optional expected SPKI sha256 hex of the endpoint")
	onion := fs.String("onion-pubkey", "", "onion mode: expected onion public key file (32 raw bytes or Tor hs_ed25519_public_key)")
	mockPub := fs.String("mock-pubkey", "", "mock backend: pinned ed25519 pubkey (hex, or a file holding hex)")
	verifierURL := fs.String("verifier-url", "", "dstack-verifier base URL (POST /verify)")
	composeHash := fs.String("compose-hash", "", "dstack: sha256 hex of the published release's app-compose; required for VERIFIED")
	appCompose := fs.String("app-compose", "", "dstack: the published release's app-compose file, byte for byte (instead of --compose-hash)")
	timeout := fs.Duration("timeout", 30*time.Second, "overall timeout")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	code, err := verify(ctx, stdout, opts{
		baseURL: *baseURL, endpoint: *endpoint, manifest: *manifest, caFile: *caFile,
		spkiPin: *spkiPin, onion: *onion, mockPub: *mockPub, verifierURL: *verifierURL,
		composeHash: *composeHash, appCompose: *appCompose,
		timeout: *timeout, extra: fs.Args(),
	})
	if err != nil {
		var ue usageError
		if errors.As(err, &ue) {
			fmt.Fprintln(stderr, "lunar-verify:", err)
			fs.Usage()
			return exitUsage
		}
		fmt.Fprintln(stdout, "FAIL", attest.Printable(err.Error()))
		fmt.Fprintln(stdout, "RESULT: FAILED")
		return exitFail
	}
	return code
}

type opts struct {
	baseURL, endpoint, manifest, caFile, spkiPin, onion, mockPub, verifierURL string
	composeHash, appCompose                                                   string
	timeout                                                                   time.Duration
	extra                                                                     []string
}

func verify(ctx context.Context, stdout io.Writer, o opts) (int, error) {
	if len(o.extra) > 0 {
		return 0, usageError{fmt.Errorf("unexpected arguments: %v", o.extra)}
	}
	if o.baseURL == "" || o.manifest == "" {
		return 0, usageError{errors.New("--url and --manifest are required")}
	}
	u, err := url.Parse(o.baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return 0, usageError{fmt.Errorf("--url %q: want an http(s) base URL", o.baseURL)}
	}
	if o.onion == "" && o.endpoint == "" {
		if u.Scheme != "https" {
			return 0, usageError{errors.New("--endpoint is required when --url is not https (or use --onion-pubkey)")}
		}
		o.endpoint = u.Host
		if u.Port() == "" {
			o.endpoint = net.JoinHostPort(u.Hostname(), "443")
		}
	}
	if o.spkiPin != "" && o.onion != "" {
		return 0, usageError{errors.New("--spki-pin and --onion-pubkey are exclusive")}
	}
	var mockKey ed25519.PublicKey
	if o.mockPub != "" {
		if mockKey, err = parseMockPubkey(o.mockPub); err != nil {
			return 0, usageError{err}
		}
	}

	composePin, err := parseComposePin(o.composeHash, o.appCompose)
	if err != nil {
		return 0, usageError{err}
	}

	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()

	var roots *x509.CertPool
	if o.caFile != "" {
		pem, err := os.ReadFile(o.caFile)
		if err != nil {
			return 0, usageError{fmt.Errorf("--ca: %w", err)}
		}
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return 0, usageError{fmt.Errorf("--ca %s: no certificates", o.caFile)}
		}
	}
	tlsConf := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}

	manifestSHA, err := attest.HashFile(o.manifest)
	if err != nil {
		return 0, usageError{fmt.Errorf("--manifest: %w", err)}
	}
	vo := attest.VerifyOptions{ManifestSHA256: manifestSHA, MockPubkey: mockKey, VerifierURL: o.verifierURL, ComposeHash: composePin}
	if o.onion != "" {
		pub, err := attest.ReadOnionPubkeyFile(o.onion)
		if err != nil {
			return 0, usageError{fmt.Errorf("--onion-pubkey: %w", err)}
		}
		if vo.OnionPubkeySHA256, err = attest.OnionPubkeySHA256(pub); err != nil {
			return 0, usageError{err}
		}
	}

	nonceBytes := make([]byte, 32)
	if _, err := rand.Read(nonceBytes); err != nil {
		return 0, err
	}
	vo.ExpectedNonce = hex.EncodeToString(nonceBytes)

	client := &http.Client{Transport: &http.Transport{TLSClientConfig: tlsConf.Clone(), Proxy: http.ProxyFromEnvironment}}
	ev, err := fetchEvidence(ctx, client, o.baseURL, vo.ExpectedNonce)
	if err != nil {
		return 0, err
	}

	var preChecks []attest.Check
	if o.onion == "" {
		spki, err := observeSPKI(ctx, o.endpoint, tlsConf)
		if err != nil {
			preChecks = append(preChecks, attest.Check{Name: "tls-endpoint", Detail: err.Error()})
		} else {
			vo.TLSSPKISHA256 = spki
			preChecks = append(preChecks, attest.Check{Name: "tls-endpoint", OK: true, Detail: "observed SPKI sha256 " + spki + " on " + o.endpoint})
			if o.spkiPin != "" {
				pin := strings.ToLower(strings.TrimSpace(o.spkiPin))
				preChecks = append(preChecks, attest.Check{Name: "spki-pin", OK: pin == spki, Detail: "pinned " + pin + ", observed " + spki})
			}
		}
	}

	res, verr := attest.Verify(ctx, ev, vo)
	checks := append(preChecks, res.Checks...)
	failed := verr != nil
	for _, c := range preChecks {
		failed = failed || !c.OK
	}

	isMock := ev.Backend == attest.BackendMock
	if isMock {
		printBanner(stdout, ev)
	}
	fmt.Fprintf(stdout, "backend: %s\nnonce sent: %s\n", attest.Printable(ev.Backend), vo.ExpectedNonce)
	for _, c := range checks {
		status := "PASS"
		if !c.OK {
			status = "FAIL"
		}
		fmt.Fprintf(stdout, "%s %-26s %s\n", status, c.Name, attest.Printable(c.Detail))
	}
	code := exitOK
	switch {
	case failed:
		fmt.Fprintln(stdout, "RESULT: FAILED")
		code = exitFail
	case res.Status == attest.StatusManualRequired:
		fmt.Fprintln(stdout, "RESULT: "+attest.StatusManualRequired+" - the binding is consistent, but the dstack quote was NOT verified.")
		fmt.Fprintln(stdout, "Verify it by hand (or rerun with --verifier-url):")
		for _, s := range res.ManualSteps {
			fmt.Fprintln(stdout, "  "+s)
		}
		code = exitManual
	case res.Status == attest.StatusCodeUnpinned:
		fmt.Fprintln(stdout, "RESULT: "+attest.StatusCodeUnpinned+" - the quote is genuine, but the code identity was NOT checked: no --compose-hash or --app-compose given.")
		fmt.Fprintln(stdout, "The endpoint may run any code, including code that logs prompts.")
		for _, s := range res.ManualSteps {
			fmt.Fprintln(stdout, "  "+s)
		}
		code = exitManual
	case res.Verified:
		fmt.Fprintln(stdout, "RESULT: "+res.Status)
	default:
		fmt.Fprintln(stdout, "RESULT: FAILED (not verified)")
		code = exitFail
	}
	if isMock {
		printBanner(stdout, ev)
	}
	return code, nil
}

func printBanner(w io.Writer, ev *attest.Evidence) {
	fmt.Fprintln(w, mockBanner)
	fmt.Fprintln(w, mockBanner)
	fmt.Fprintln(w, "#### "+attest.MockWarningText+" ####")
	if ev.MockWarning != "" && ev.MockWarning != attest.MockWarningText {
		fmt.Fprintf(w, "#### evidence mock_warning: %q ####\n", ev.MockWarning)
	}
	fmt.Fprintln(w, mockBanner)
}

func fetchEvidence(ctx context.Context, client *http.Client, base, nonce string) (*attest.Evidence, error) {
	u := strings.TrimRight(base, "/") + "/attestation?nonce=" + url.QueryEscape(nonce)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch attestation: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("fetch attestation: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch attestation: HTTP %d: %.200q", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var ev attest.Evidence
	if err := json.Unmarshal(body, &ev); err != nil {
		return nil, fmt.Errorf("fetch attestation: decode: %w", err)
	}
	return &ev, nil
}

// observeSPKI dials the endpoint, verifies its chain against conf's roots and
// returns the sha256 of the leaf's SubjectPublicKeyInfo.
func observeSPKI(ctx context.Context, endpoint string, conf *tls.Config) (string, error) {
	d := tls.Dialer{Config: conf.Clone()}
	conn, err := d.DialContext(ctx, "tcp", endpoint)
	if err != nil {
		return "", fmt.Errorf("TLS dial %s: %w", endpoint, err)
	}
	defer conn.Close()
	state := conn.(*tls.Conn).ConnectionState()
	if len(state.PeerCertificates) == 0 {
		return "", fmt.Errorf("TLS %s: no peer certificate", endpoint)
	}
	return attest.SPKISHA256(state.PeerCertificates[0]), nil
}

// parseComposePin returns the expected compose hash from --compose-hash or
// from the bytes of the --app-compose file ("" if neither is given).
func parseComposePin(hash, file string) (string, error) {
	switch {
	case hash != "" && file != "":
		return "", errors.New("--compose-hash and --app-compose are exclusive")
	case file != "":
		pin, err := attest.HashFile(file)
		if err != nil {
			return "", fmt.Errorf("--app-compose: %w", err)
		}
		return pin, nil
	case hash != "":
		pin := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(hash)), "0x")
		if !attest.IsComposeHash(pin) {
			return "", fmt.Errorf("--compose-hash %q: want 64 hex digits", hash)
		}
		return pin, nil
	}
	return "", nil
}

func parseMockPubkey(v string) (ed25519.PublicKey, error) {
	s := strings.TrimSpace(v)
	if b, err := hex.DecodeString(s); err == nil && len(b) == ed25519.PublicKeySize {
		return ed25519.PublicKey(b), nil
	}
	data, err := os.ReadFile(v)
	if err != nil {
		return nil, fmt.Errorf("--mock-pubkey: neither 64 hex digits nor a readable file: %w", err)
	}
	b, err := hex.DecodeString(strings.TrimSpace(string(data)))
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("--mock-pubkey %s: want %d bytes of hex", v, ed25519.PublicKeySize)
	}
	return ed25519.PublicKey(b), nil
}
