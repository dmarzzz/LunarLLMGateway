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
	"slices"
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
	StatusHostUnbound    = "UNVERIFIED-ENDPOINT"
	StatusFailed         = "FAILED"
)

// tcbUpToDate is the only TCB status accepted without an explicit override.
const tcbUpToDate = "UpToDate"

// VerifyOptions holds what the verifier knows independently of the evidence.
type VerifyOptions struct {
	ExpectedNonce     string // the nonce this verifier just sent
	ManifestSHA256    string // sha256 of the verifier's local manifest
	TLSSPKISHA256     string // SPKI sha256 the verifier observed on the TLS endpoint
	OnionPubkeySHA256 string // expected onion key sha256 (onion mode; overrides TLS)
	// OnionHostPubkeySHA256 is the sha256 of the key decoded from the .onion
	// address the evidence was fetched from. In onion mode it must equal
	// OnionPubkeySHA256. Any other host can relay the evidence of the genuine
	// service, so without it the result is never Verified.
	OnionHostPubkeySHA256 string
	MockPubkey            ed25519.PublicKey // pinned mock key; mock evidence fails without it
	VerifierURL           string            // optional dstack-verifier base URL
	// ComposeHash is the sha256 (64 lowercase hex digits) of the published
	// release's app-compose. It is the only thing that identifies the code in
	// the CVM: the manifest hash is merely a claim made by that code. dstack
	// evidence is never VERIFIED without it.
	ComposeHash string
	// OSImageHash is the sha256 (64 lowercase hex digits) of the dstack OS
	// image the release runs on. The guest OS is what reports the compose hash
	// and what keeps the operator out, and the hardware only measures it, so
	// dstack evidence is never VERIFIED without this pin either.
	OSImageHash string
	// AllowTCBStatus lists platform TCB statuses accepted besides UpToDate.
	AllowTCBStatus []string
	HTTPClient     *http.Client // for the dstack-verifier; default has a 60s timeout
}

// Check is one named verification step.
type Check struct {
	Name   string
	OK     bool
	Detail string
}

// Result is the outcome of Verify. Verified is true only when every check
// passed and the evidence was verified end to end (mock counts, with its
// warning; dstack without a verifier or without a pinned compose hash and OS
// image hash does not, nor does onion mode over a host that is not the onion).
type Result struct {
	Backend     string
	Status      string
	Verified    bool
	Mock        bool
	LunarPubkey string // only populated for VERIFIED dstack evidence with a bound receiver key
	Checks      []Check
	Notes       []string // facts worth showing that no check gates on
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

	if ev.LunarPubkey != "" || ev.Binding.LunarPubkeySHA256 != "" {
		digest, err := lunarPubkeySHA256(ev.LunarPubkey)
		res.add("lunar-key", err == nil && eq(digest, ev.Binding.LunarPubkeySHA256),
			"SHA-256 of the raw X25519 public key must match lunar_pubkey_sha256")
	}

	if opts.OnionPubkeySHA256 != "" {
		hostOK, host := true, "not a .onion address"
		if opts.OnionHostPubkeySHA256 != "" {
			hostOK, host = eq(opts.OnionHostPubkeySHA256, opts.OnionPubkeySHA256), short(opts.OnionHostPubkeySHA256)
		}
		res.add("endpoint-key", hostOK && ev.Binding.TLSSPKISHA256 == "" && eq(ev.Binding.OnionPubkeySHA256, opts.OnionPubkeySHA256),
			"evidence onion_pubkey_sha256 %s, expected %s, key of the contacted host %s",
			short(ev.Binding.OnionPubkeySHA256), short(opts.OnionPubkeySHA256), host)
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
	if opts.OnionPubkeySHA256 != "" && opts.OnionHostPubkeySHA256 == "" {
		if res.Verified {
			res.Verified = false
			res.Status = StatusHostUnbound
		}
		res.ManualSteps = append(res.ManualSteps,
			"The evidence did not come from a .onion address, so any host could have relayed it: rerun against the gateway's own .onion address.")
	}
	if res.Verified && res.Status == StatusVerified {
		res.LunarPubkey = ev.LunarPubkey
	}
	return res, nil
}

func verifyMock(res *Result, ev *Evidence, opts VerifyOptions, rd [32]byte) {
	if opts.ComposeHash != "" {
		res.add("compose-hash-pin", false, "a compose hash is pinned, but mock evidence carries no code identity")
	}
	if opts.OSImageHash != "" {
		res.add("os-image-hash-pin", false, "an OS image hash is pinned, but mock evidence carries no code identity")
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

// verifierResponse is the part of dstack-verifier's reply that is checked
// (github.com/Dstack-TEE/dstack, dstack/verifier/src/types.rs). is_valid alone
// is not enough: it ignores the TCB status (except Revoked) and whether the OS
// image is a development build.
type verifierResponse struct {
	IsValid bool   `json:"is_valid"`
	Reason  string `json:"reason"`
	Details struct {
		OSImageHashVerified bool     `json:"os_image_hash_verified"`
		OSImageIsDev        *bool    `json:"os_image_is_dev"` // null: the verifier did not see the image metadata
		OSImageVersion      string   `json:"os_image_version"`
		TEEVariant          string   `json:"tee_variant"`
		ReportData          string   `json:"report_data"`
		TCBStatus           string   `json:"tcb_status"`
		AdvisoryIDs         []string `json:"advisory_ids"`
		KeyProvider         *struct {
			Name string `json:"name"`
		} `json:"key_provider"`
		AppInfo struct {
			ComposeHash string `json:"compose_hash"`
			OSImageHash string `json:"os_image_hash"`
		} `json:"app_info"`
	} `json:"details"`
}

// checkTCB requires an up-to-date platform, or a status the caller allowed.
func checkTCB(res *Result, vr *verifierResponse, allow []string) {
	status := vr.Details.TCBStatus
	advisories := make([]string, 0, len(vr.Details.AdvisoryIDs))
	for _, a := range vr.Details.AdvisoryIDs {
		advisories = append(advisories, strconv.QuoteToASCII(truncate(a, 200)))
	}
	ok, how := status == tcbUpToDate, "want "+tcbUpToDate
	if !ok && status != "" && slices.Contains(allow, status) {
		ok, how = true, "NOT "+tcbUpToDate+", explicitly allowed"
	}
	res.add("dstack-tcb-status", ok, "tcb_status %s (%s), advisories [%s]", short(status), how, strings.Join(advisories, ", "))
}

// checkOSImage rejects development images and returns the OS image hash bound
// to the quote ("" if a check failed).
func checkOSImage(res *Result, vr *verifierResponse) string {
	d := vr.Details
	dev := "unknown (null), only a pinned os_image_hash can exclude a dev image"
	if d.OSImageIsDev != nil {
		dev = strconv.FormatBool(*d.OSImageIsDev)
	}
	devOK := res.add("dstack-os-image-dev", d.OSImageIsDev == nil || !*d.OSImageIsDev, "os_image_is_dev %s", dev)
	hash := strings.ToLower(d.AppInfo.OSImageHash)
	hashOK := res.add("dstack-os-image-hash", d.OSImageHashVerified && isSHA256Hex(hash),
		"quote os_image_hash %s (must be present), os_image_hash_verified=%v", short(hash), d.OSImageHashVerified)
	if !devOK || !hashOK {
		return ""
	}
	return hash
}

func verifyDstack(ctx context.Context, res *Result, ev *Evidence, opts VerifyOptions, rd [32]byte) {
	padded := Pad64(rd)
	want64 := hex.EncodeToString(padded[:])
	d := ev.Dstack
	if d == nil || (d.Attestation == "" && d.Quote == "") {
		res.add("dstack-attestation", false, "evidence has no dstack attestation")
		return
	}
	if d.Attestation != "" && d.Quote != "" {
		res.add("dstack-attestation", false, "evidence has both an attestation and a quote")
		return
	}
	if _, err := hex.DecodeString(d.Attestation + d.Quote); err != nil {
		res.add("dstack-attestation", false, "attestation is not hex: %v", err)
		return
	}
	if d.Quote != "" {
		res.Notes = append(res.Notes, "evidence is a quote with its event log (dstack OS 0.5.x), not a /v1 attestation")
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
	if opts.OSImageHash != "" && !isSHA256Hex(opts.OSImageHash) {
		res.add("os-image-hash-pin", false, "pinned OS image hash %s is not 64 lowercase hex digits", short(opts.OSImageHash))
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

	vr, err := callVerifier(ctx, opts, d)
	if err != nil {
		res.add("dstack-verifier", false, "%v", err)
		return
	}
	valid := res.add("dstack-verifier", vr.IsValid, "is_valid=%v reason=%q", vr.IsValid, vr.Reason)
	checkTCB(res, vr, opts.AllowTCBStatus)
	if !valid {
		return
	}
	provider := ""
	if vr.Details.KeyProvider != nil {
		provider = vr.Details.KeyProvider.Name
	}
	res.Notes = append(res.Notes, fmt.Sprintf("tee_variant %s, os_image_version %s, key_provider %s (the app-compose selects it; anything but \"kms\" is not KMS-backed)",
		short(vr.Details.TEEVariant), short(vr.Details.OSImageVersion), short(provider)))
	got := strings.ToLower(vr.Details.ReportData)
	res.add("dstack-quote-report-data", strings.HasPrefix(got, want64),
		"quote report_data %s, expected %s", short(got), short(want64))
	osImage := checkOSImage(res, vr)
	quoted := strings.ToLower(vr.Details.AppInfo.ComposeHash)
	if !res.add("dstack-quote-compose-hash", IsComposeHash(quoted) && (claimed == "" || eq(quoted, claimed)),
		"quote compose_hash %s (must be present), evidence %s", short(quoted), short(claimed)) {
		return
	}
	if opts.ComposeHash != "" {
		res.add("compose-hash-pin", eq(quoted, opts.ComposeHash),
			"quote compose_hash %s, pinned %s", short(quoted), short(opts.ComposeHash))
	}
	if opts.OSImageHash != "" && osImage != "" {
		res.add("os-image-hash-pin", eq(osImage, opts.OSImageHash),
			"quote os_image_hash %s, pinned %s", short(osImage), short(opts.OSImageHash))
	}
	if len(res.Failed()) > 0 {
		return
	}
	if opts.ComposeHash == "" || opts.OSImageHash == "" {
		res.Status = StatusCodeUnpinned
		res.ManualSteps = unpinnedSteps(quoted, osImage, opts)
		return
	}
	res.Verified = true
	res.Status = StatusVerified
}

// callVerifier sends the evidence in the one of dstack-verifier's two request
// forms that fits it: an attestation, or a quote with its event log and VM
// config (dstack OS 0.5.x).
func callVerifier(ctx context.Context, opts VerifyOptions, d *DstackEvidence) (*verifierResponse, error) {
	request := map[string]string{"attestation": d.Attestation}
	if d.Attestation == "" {
		request = map[string]string{"quote": d.Quote, "event_log": string(d.EventLog), "vm_config": d.VMConfig}
	}
	body, err := json.Marshal(request)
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
	save, request := "Save the evidence's dstack.attestation hex.", `{"attestation":"<hex>"}`
	if d != nil && d.Attestation == "" && d.Quote != "" {
		save = "Save the evidence's dstack.quote hex, dstack.event_log (as one JSON string) and dstack.vm_config."
		request = `{"quote":"<hex>","event_log":"<event log>","vm_config":"<vm config>"}`
	}
	return []string{
		"compose_hash: " + compose + " (claimed by the endpoint, not verified)",
		"expected report_data (64 bytes, zero-padded): " + want64,
		"1. " + save + " Check it with a dstack-verifier " +
			"(github.com/Dstack-TEE/dstack, dstack/verifier): " +
			`curl -s -H 'Content-Type: application/json' -d '` + request + `' http://localhost:8080/verify | jq ` +
			"and require is_valid=true and details.report_data == the expected report_data above, " +
			"or rerun lunar-verify with --verifier-url, --compose-hash and --os-image-hash, which also makes the checks of steps 3 and 4.",
		"2. Or take the TDX quote (dstack.quote, or the attestation's MessagePack field platform.data.quote) and check it with Phala's API: " +
			`curl -s -X POST https://cloud-api.phala.com/api/v1/attestations/verify -H 'Content-Type: application/json' -d '{"hex":"<quote hex>"}' ` +
			"(require quote.verified=true), or offline with dcap-qvl (github.com/Phala-Network/dcap-qvl, `dcap-qvl verify <quote file>`). " +
			"The quote's report_data must equal the expected report_data above. This checks the quote only, not the OS image.",
		"3. Check the platform TCB, which is_valid ignores: require tcb_status == " + tcbUpToDate + " (details.tcb_status, or the status printed by dcap-qvl) " +
			"and read every entry of advisory_ids. Any other status means known platform vulnerabilities may be open.",
		"4. Check the OS image, which reports the compose hash and keeps the operator out: require details.os_image_hash_verified=true, " +
			"details.app_info.os_image_hash == the published release's dstack OS image hash, and details.os_image_is_dev not true. " +
			"null means unknown: only the os_image_hash comparison excludes a dev image then. Without a dstack-verifier, recompute MRTD and RTMR0-2 " +
			"from the published OS image with dstack-mr and compare them with the quote.",
		"5. Check sha256(app_compose) == compose_hash == the payload of the RTMR3 event named 'compose-hash' in the event log, " +
			"and replay the event log to the quote's RTMR3.",
		"6. Read app_compose: every image must be pinned by @sha256 digest, and compose_hash must equal the published release's compose hash. " +
			"A genuine quote over any other compose hash proves only that someone else's code runs in a TEE.",
		"7. Optional: if the app is governed by a DstackApp contract, check the hash is allowed on chain: " +
			"cast call <DstackApp address> 'allowedComposeHashes(bytes32)(bool)' 0x" + castArg + " --rpc-url <rpc>",
	}
}

// unpinnedSteps says what is still missing when the quote is genuine but the
// caller did not say which code it expects. compose and osImage are the
// validated hashes from the quote.
func unpinnedSteps(compose, osImage string, opts VerifyOptions) []string {
	steps := []string{
		"compose_hash from the quote: " + compose,
		"os_image_hash from the quote: " + osImage,
		"Get the missing values from a source you trust, not from this endpoint, then rerun with:",
	}
	if opts.ComposeHash == "" {
		steps = append(steps, "--compose-hash <published hash> or --app-compose <published app-compose file>")
	}
	if opts.OSImageHash == "" {
		steps = append(steps, "--os-image-hash <hash of the production dstack OS image the release runs on>")
	}
	return steps
}

// IsComposeHash reports whether s is a sha256 in the only form accepted for
// compose hashes: exactly 64 lowercase hex digits.
func IsComposeHash(s string) bool { return isSHA256Hex(s) }

func isSHA256Hex(s string) bool { return len(s) == 64 && isLowerHex(s) }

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
