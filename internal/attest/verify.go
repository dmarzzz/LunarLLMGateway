package attest

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Verification statuses.
const (
	StatusVerified       = "VERIFIED"
	StatusMockVerified   = "MOCK-VERIFIED (NOT A TEE)"
	StatusManualRequired = "UNVERIFIED-MANUAL"
	StatusCodeUnpinned   = "UNVERIFIED-CODE-IDENTITY"
	StatusFailed         = "FAILED"
)

// VerifyOptions holds what the verifier knows independently of the evidence.
type VerifyOptions struct {
	ExpectedNonce     string            // the nonce this verifier just sent
	ManifestSHA256    string            // sha256 of the verifier's local manifest
	TLSSPKISHA256     string            // SPKI sha256 the verifier observed on the TLS endpoint
	OnionPubkeySHA256 string            // expected onion key sha256 (onion mode; overrides TLS)
	MockPubkey        ed25519.PublicKey // pinned mock key; mock evidence fails without it
	VerifierURL       string            // optional dstack-verifier base URL
	// ComposeHash is the sha256 (64 lowercase hex digits) of the published
	// release's app-compose. It is the only thing that identifies the code in
	// the CVM: the manifest hash is merely a claim made by that code. dstack
	// evidence is never VERIFIED without it.
	ComposeHash string
	HTTPClient  *http.Client // for the dstack-verifier; default has a 60s timeout
}

// Check is one named verification step.
type Check struct {
	Name   string
	OK     bool
	Detail string
}

// Result is the outcome of Verify. Verified is true only when every check
// passed and the evidence was verified end to end (mock counts, with its
// warning; dstack without a verifier or without a pinned compose hash does not).
type Result struct {
	Backend     string
	Status      string
	Verified    bool
	Mock        bool
	Checks      []Check
	ManualSteps []string
}

func (r *Result) add(name string, ok bool, format string, args ...any) bool {
	r.Checks = append(r.Checks, Check{Name: name, OK: ok, Detail: fmt.Sprintf(format, args...)})
	return ok
}

// Failed returns the failed checks.
func (r *Result) Failed() []Check {
	var out []Check
	for _, c := range r.Checks {
		if !c.OK {
			out = append(out, c)
		}
	}
	return out
}

// Verify checks evidence against what the verifier knows. It runs every check
// it can, records each in the Result, and returns an error naming the failed
// checks if any failed.
func Verify(ctx context.Context, ev *Evidence, opts VerifyOptions) (Result, error) {
	res := Result{Backend: ev.Backend}

	res.add("version", ev.Version == EvidenceVersion, "evidence version %d (want %d)", ev.Version, EvidenceVersion)
	switch ev.Backend {
	case BackendMock, BackendDstack:
		res.add("backend", true, "backend %q", ev.Backend)
	default:
		res.add("backend", false, "unknown backend %q", ev.Backend)
	}
	res.Mock = ev.Backend == BackendMock

	if err := ev.Binding.Validate(); err != nil {
		res.add("binding", false, "%v", err)
	} else {
		res.add("binding", true, "well-formed")
	}

	res.add("nonce", opts.ExpectedNonce != "" && eq(ev.Binding.Nonce, opts.ExpectedNonce),
		"evidence nonce %s, sent %s", short(ev.Binding.Nonce), short(opts.ExpectedNonce))
	res.add("manifest", opts.ManifestSHA256 != "" && eq(ev.Binding.ManifestSHA256, opts.ManifestSHA256),
		"evidence manifest_sha256 %s, local manifest %s", short(ev.Binding.ManifestSHA256), short(opts.ManifestSHA256))

	if opts.OnionPubkeySHA256 != "" {
		res.add("endpoint-key", ev.Binding.TLSSPKISHA256 == "" && eq(ev.Binding.OnionPubkeySHA256, opts.OnionPubkeySHA256),
			"evidence onion_pubkey_sha256 %s, expected %s", short(ev.Binding.OnionPubkeySHA256), short(opts.OnionPubkeySHA256))
	} else {
		res.add("endpoint-key", opts.TLSSPKISHA256 != "" && ev.Binding.OnionPubkeySHA256 == "" && eq(ev.Binding.TLSSPKISHA256, opts.TLSSPKISHA256),
			"evidence tls_spki_sha256 %s, observed on endpoint %s", short(ev.Binding.TLSSPKISHA256), short(opts.TLSSPKISHA256))
	}

	rd := ReportData(ev.Binding)
	rdHex := hex.EncodeToString(rd[:])
	res.add("report-data", eq(ev.ReportData, rdHex),
		"evidence report_data %s, recomputed %s", short(ev.ReportData), short(rdHex))

	switch ev.Backend {
	case BackendMock:
		verifyMock(&res, ev, opts, rd)
	case BackendDstack:
		verifyDstack(ctx, &res, ev, opts, rd)
	}

	failed := res.Failed()
	if len(failed) > 0 {
		res.Status = StatusFailed
		res.Verified = false
		errs := make([]error, 0, len(failed))
		for _, c := range failed {
			errs = append(errs, fmt.Errorf("%s: %s", c.Name, c.Detail))
		}
		return res, errors.Join(errs...)
	}
	return res, nil
}

func verifyMock(res *Result, ev *Evidence, opts VerifyOptions, rd [32]byte) {
	if opts.ComposeHash != "" {
		res.add("compose-hash-pin", false, "a compose hash is pinned, but mock evidence carries no code identity")
	}
	res.add("mock-warning", ev.MockWarning == MockWarningText, "mock_warning %q", ev.MockWarning)
	if ev.Mock == nil {
		res.add("mock-signature", false, "evidence has no mock section")
		return
	}
	if len(opts.MockPubkey) != ed25519.PublicKeySize {
		res.add("mock-pubkey-pin", false, "no pinned mock pubkey given; the key inside the evidence is never trusted")
		return
	}
	pin := hex.EncodeToString(opts.MockPubkey)
	if !res.add("mock-pubkey-pin", eq(ev.Mock.PubkeyEd25519, pin),
		"evidence pubkey %s, pinned %s", short(ev.Mock.PubkeyEd25519), short(pin)) {
		return
	}
	sig, err := hex.DecodeString(ev.Mock.Signature)
	ok := err == nil && len(sig) == ed25519.SignatureSize && ed25519.Verify(opts.MockPubkey, MockSigningMessage(rd), sig)
	if !res.add("mock-signature", ok, "ed25519 over recomputed report_data with the pinned key") {
		return
	}
	if len(res.Failed()) == 0 {
		res.Verified = true
		res.Status = StatusMockVerified
	}
}

type verifierResponse struct {
	IsValid bool   `json:"is_valid"`
	Reason  string `json:"reason"`
	Details struct {
		ReportData string `json:"report_data"`
		AppInfo    struct {
			ComposeHash string `json:"compose_hash"`
		} `json:"app_info"`
	} `json:"details"`
}

func verifyDstack(ctx context.Context, res *Result, ev *Evidence, opts VerifyOptions, rd [32]byte) {
	padded := Pad64(rd)
	want64 := hex.EncodeToString(padded[:])
	d := ev.Dstack
	if d == nil || d.Attestation == "" {
		res.add("dstack-attestation", false, "evidence has no dstack attestation")
		return
	}
	if _, err := hex.DecodeString(d.Attestation); err != nil {
		res.add("dstack-attestation", false, "attestation is not hex: %v", err)
		return
	}
	res.add("dstack-report-data-64", eq(d.ReportData64, want64), "report_data sent to dstack %s, expected %s", short(d.ReportData64), short(want64))
	if d.ComposeHash != "" && !IsComposeHash(d.ComposeHash) {
		res.add("compose-hash", false, "evidence compose_hash %s is not 64 lowercase hex digits", short(d.ComposeHash))
		return
	}
	if opts.ComposeHash != "" && !IsComposeHash(opts.ComposeHash) {
		res.add("compose-hash-pin", false, "pinned compose hash %s is not 64 lowercase hex digits", short(opts.ComposeHash))
		return
	}
	// claimed is what the endpoint says it runs. It can only make checks
	// fail; trust comes from the quote's compose hash matching the pin.
	claimed := d.ComposeHash
	if d.AppCompose != "" {
		sum := sha256.Sum256([]byte(d.AppCompose))
		got := hex.EncodeToString(sum[:])
		if claimed == "" {
			claimed = got
		}
		res.add("compose-hash", eq(got, claimed), "sha256(app_compose) %s, compose_hash %s", short(got), short(d.ComposeHash))
	}

	if opts.VerifierURL == "" {
		if opts.ComposeHash != "" && claimed != "" {
			res.add("compose-hash-pin", eq(claimed, opts.ComposeHash),
				"evidence compose_hash %s (claimed, not yet checked against the quote), pinned %s", short(claimed), short(opts.ComposeHash))
		}
		res.Status = StatusManualRequired
		res.ManualSteps = ManualSteps(ev, want64)
		return
	}

	vr, err := callVerifier(ctx, opts, d.Attestation)
	if err != nil {
		res.add("dstack-verifier", false, "%v", err)
		return
	}
	if !res.add("dstack-verifier", vr.IsValid, "is_valid=%v reason=%q", vr.IsValid, vr.Reason) {
		return
	}
	got := strings.ToLower(vr.Details.ReportData)
	res.add("dstack-quote-report-data", strings.HasPrefix(got, want64),
		"quote report_data %s, expected %s", short(got), short(want64))
	quoted := strings.ToLower(vr.Details.AppInfo.ComposeHash)
	if !res.add("dstack-quote-compose-hash", IsComposeHash(quoted) && (claimed == "" || eq(quoted, claimed)),
		"quote compose_hash %s (must be present), evidence %s", short(quoted), short(claimed)) {
		return
	}
	if opts.ComposeHash == "" {
		res.Status = StatusCodeUnpinned
		res.ManualSteps = unpinnedSteps(quoted)
		return
	}
	res.add("compose-hash-pin", eq(quoted, opts.ComposeHash),
		"quote compose_hash %s, pinned %s", short(quoted), short(opts.ComposeHash))
	if len(res.Failed()) == 0 {
		res.Verified = true
		res.Status = StatusVerified
	}
}

func callVerifier(ctx context.Context, opts VerifyOptions, attestation string) (*verifierResponse, error) {
	body, err := json.Marshal(map[string]string{"attestation": attestation})
	if err != nil {
		return nil, err
	}
	url := strings.TrimRight(opts.VerifierURL, "/") + "/verify"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("POST %s: %w", url, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("POST %s: %w", url, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("POST %s: HTTP %d: %q", url, resp.StatusCode, truncate(string(data), 200))
	}
	var vr verifierResponse
	if err := json.Unmarshal(data, &vr); err != nil {
		return nil, fmt.Errorf("POST %s: decode: %w", url, err)
	}
	return &vr, nil
}

// ManualSteps lists how to verify dstack evidence by hand when no
// dstack-verifier is configured. want64 is the expected 64-byte report_data
// in hex. The evidence is server-controlled, so its compose hash is only
// quoted (and put into the cast command) if it is well-formed.
func ManualSteps(ev *Evidence, want64 string) []string {
	d := ev.Dstack
	compose, castArg := "(missing from evidence)", "<compose_hash from the quote>"
	if d != nil && d.ComposeHash != "" {
		compose = "(malformed in evidence)"
		if IsComposeHash(d.ComposeHash) {
			compose, castArg = d.ComposeHash, d.ComposeHash
		}
	}
	return []string{
		"compose_hash: " + compose + " (claimed by the endpoint, not verified)",
		"expected report_data (64 bytes, zero-padded): " + want64,
		"1. Save the evidence's dstack.attestation hex. Check it with a dstack-verifier " +
			"(github.com/Dstack-TEE/dstack, dstack/verifier): " +
			`curl -s -H 'Content-Type: application/json' -d '{"attestation":"<hex>"}' http://localhost:8080/verify | jq ` +
			"and require is_valid=true and details.report_data == the expected report_data above, " +
			"or rerun lunar-verify with --verifier-url and --compose-hash.",
		"2. Or extract the TDX quote (attestation MessagePack field platform.data.quote) and check it with Phala's API: " +
			`curl -s -X POST https://cloud-api.phala.com/api/v1/attestations/verify -H 'Content-Type: application/json' -d '{"hex":"<quote hex>"}' ` +
			"(require quote.verified=true), or offline with dcap-qvl (github.com/Phala-Network/dcap-qvl, `dcap-qvl verify <quote file>`). " +
			"The quote's report_data must equal the expected report_data above.",
		"3. Check sha256(app_compose) == compose_hash == the payload of the RTMR3 event named 'compose-hash' in the event log, " +
			"and replay the event log to the quote's RTMR3.",
		"4. Read app_compose: every image must be pinned by @sha256 digest, and compose_hash must equal the published release's compose hash. " +
			"A genuine quote over any other compose hash proves only that someone else's code runs in a TEE.",
		"5. Optional: if the app is governed by a DstackApp contract, check the hash is allowed on chain: " +
			"cast call <DstackApp address> 'allowedComposeHashes(bytes32)(bool)' 0x" + castArg + " --rpc-url <rpc>",
	}
}

// unpinnedSteps says what is still missing when the quote is genuine but the
// caller did not say which code it expects. quoted is the validated compose
// hash from the quote.
func unpinnedSteps(quoted string) []string {
	return []string{
		"compose_hash from the quote: " + quoted,
		"1. Get the compose hash (or the exact app-compose file) of the published release from a source you trust, not from this endpoint.",
		"2. Rerun with --compose-hash <published hash> or --app-compose <published file>.",
	}
}

// IsComposeHash reports whether s is a sha256 in the only form accepted for
// compose hashes: exactly 64 lowercase hex digits.
func IsComposeHash(s string) bool { return len(s) == 64 && isLowerHex(s) }

func eq(a, b string) bool {
	return len(a) == len(b) && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// short renders a possibly server-supplied value for check details: "(none)"
// if empty, hex as is, anything else quoted and escaped. Long values are cut.
func short(s string) string {
	switch {
	case s == "":
		return "(none)"
	case isLowerHex(s):
		return truncate(s, 200)
	default:
		return strconv.QuoteToASCII(truncate(s, 200))
	}
}

// Printable escapes every non-printable character (newlines, terminal escape
// sequences, bidi controls), so that text carrying server-supplied parts
// stays on one line and cannot forge output.
func Printable(s string) string {
	var sb strings.Builder
	for _, r := range s {
		if strconv.IsPrint(r) {
			sb.WriteRune(r)
			continue
		}
		sb.WriteString(strings.Trim(strconv.QuoteRuneToASCII(r), "'"))
	}
	return sb.String()
}
