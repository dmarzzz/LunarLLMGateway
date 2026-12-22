package attest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testAppCompose = `{"manifest_version":2,"name":"lunar","docker_compose_file":"services: {}"}`

func composeHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// Keep Unix socket paths short even when macOS gives us a long TMPDIR.
func serveGuest(t *testing.T, handler http.Handler) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "guest-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return sock
}

// fakeDstack serves the guest agent API on a unix socket. tcbAsString selects
// whether tcb_info is a JSON string (as dstack returns it) or an object.
func fakeDstack(t *testing.T, tcbAsString bool) (sock string, gotReportData *string) {
	t.Helper()
	var got string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/Attest", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ReportData string `json:"report_data"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if len(req.ReportData) != 128 || !strings.HasSuffix(req.ReportData, strings.Repeat("0", 64)) {
			t.Errorf("report_data not padded to 64 bytes: %q", req.ReportData)
		}
		got = req.ReportData
		// The fake "attestation" embeds the report data so the fake verifier can echo it.
		json.NewEncoder(w).Encode(map[string]string{"attestation": "a77e57" + req.ReportData})
	})
	mux.HandleFunc("GET /v1/Info", func(w http.ResponseWriter, r *http.Request) {
		tcb := map[string]any{"app_compose": testAppCompose, "event_log": []map[string]string{{"event": "compose-hash", "event_payload": composeHash(testAppCompose)}}}
		var tcbField any = tcb
		if tcbAsString {
			b, _ := json.Marshal(tcb)
			tcbField = string(b)
		}
		json.NewEncoder(w).Encode(map[string]any{
			"app_id": "abcd", "instance_id": "ef01", "compose_hash": composeHash(testAppCompose), "tcb_info": tcbField,
		})
	})
	return serveGuest(t, mux), &got
}

func dstackEvidence(t *testing.T, d *DstackBackend, b Binding) *Evidence {
	t.Helper()
	rd := ReportData(b)
	ev := &Evidence{Version: EvidenceVersion, Binding: b, ReportData: hex.EncodeToString(rd[:])}
	if err := d.Attest(context.Background(), rd, ev); err != nil {
		t.Fatal(err)
	}
	return ev
}

func TestDstackBackend(t *testing.T) {
	for _, asString := range []bool{true, false} {
		sock, got := fakeDstack(t, asString)
		ev := dstackEvidence(t, &DstackBackend{SockPath: sock}, vecBinding())
		rd := ReportData(vecBinding())
		want := hex.EncodeToString(rd[:]) + strings.Repeat("00", 32)
		if *got != want || ev.Dstack.ReportData64 != want {
			t.Fatalf("report_data sent %q, want %q", *got, want)
		}
		if ev.Backend != BackendDstack || ev.MockWarning != "" || ev.Mock != nil {
			t.Fatalf("labels %+v", ev)
		}
		d := ev.Dstack
		if d.ComposeHash != composeHash(testAppCompose) || d.AppCompose != testAppCompose || d.AppID != "abcd" || d.InstanceID != "ef01" || len(d.EventLog) == 0 {
			t.Fatalf("dstack evidence %+v", d)
		}
	}
}

func TestDstackAppComposeFile(t *testing.T) {
	sock, _ := fakeDstack(t, true)
	f := filepath.Join(t.TempDir(), "app-compose.json")
	os.WriteFile(f, []byte(`{"from":"file"}`), 0o644)
	ev := dstackEvidence(t, &DstackBackend{SockPath: sock, AppComposePath: f}, vecBinding())
	if ev.Dstack.AppCompose != `{"from":"file"}` {
		t.Fatalf("app_compose %q", ev.Dstack.AppCompose)
	}
}

func TestDstackBackendErrors(t *testing.T) {
	cases := map[string]string{
		"non-2xx": serveGuest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "no", 500) })),
		"empty attestation": serveGuest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"attestation":""}`))
		})),
		"no socket": filepath.Join(t.TempDir(), "missing.sock"),
	}
	for name, sock := range cases {
		var rd [32]byte
		if err := (&DstackBackend{SockPath: sock}).Attest(context.Background(), rd, &Evidence{}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// fakeVerifier mimics dstack-verifier's POST /verify.
func fakeVerifier(t *testing.T, valid bool, reportData func(att string) string) string {
	t.Helper()
	return fakeVerifierCompose(t, valid, reportData, composeHash(testAppCompose))
}

// fakeVerifierCompose is fakeVerifier with a chosen quote compose hash.
func fakeVerifierCompose(t *testing.T, valid bool, reportData func(att string) string, compose string) string {
	t.Helper()
	return fakeVerifierDetails(t, valid, reportData, compose, nil)
}

var testOSImage = strings.Repeat("05", 32)

// fakeVerifierDetails lets edit change the details of a reply that is
// otherwise that of an up-to-date platform with a production OS image.
func fakeVerifierDetails(t *testing.T, valid bool, reportData func(att string) string, compose string, edit func(details, appInfo map[string]any)) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/verify" {
			http.Error(w, "bad route", 404)
			return
		}
		var req struct {
			Attestation string `json:"attestation"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		appInfo := map[string]any{"compose_hash": compose, "os_image_hash": testOSImage}
		details := map[string]any{
			"quote_verified":         valid,
			"os_image_hash_verified": true,
			"os_image_is_dev":        false,
			"os_image_version":       "0.5.10",
			"tee_variant":            "dstack-tdx",
			"report_data":            reportData(req.Attestation),
			"tcb_status":             "UpToDate",
			"advisory_ids":           []string{},
			"key_provider":           map[string]string{"name": "kms", "id": "00"},
			"app_info":               appInfo,
		}
		if edit != nil {
			edit(details, appInfo)
		}
		json.NewEncoder(w).Encode(map[string]any{"is_valid": valid, "reason": nil, "details": details})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func echoReportData(att string) string { return strings.ToUpper(strings.TrimPrefix(att, "a77e57")) }

func dstackOpts() VerifyOptions {
	return VerifyOptions{ExpectedNonce: vecNonce, ManifestSHA256: vecManifest, TLSSPKISHA256: vecTLS}
}

func TestDstackVerifierPasses(t *testing.T) {
	sock, _ := fakeDstack(t, true)
	ev := dstackEvidence(t, &DstackBackend{SockPath: sock}, vecBinding())
	opts := dstackOpts()
	opts.VerifierURL = fakeVerifier(t, true, echoReportData)
	opts.ComposeHash = composeHash(testAppCompose)
	opts.OSImageHash = testOSImage
	res, err := Verify(context.Background(), ev, opts)
	if err != nil || !res.Verified || res.Status != StatusVerified || res.Mock {
		t.Fatalf("%v %+v", err, res)
	}
}

func TestDstackVerifierTamper(t *testing.T) {
	sock, _ := fakeDstack(t, true)
	cases := map[string]struct {
		verifier func(t *testing.T) string
		ev       func(*Evidence)
	}{
		"is_valid false": {verifier: func(t *testing.T) string { return fakeVerifier(t, false, echoReportData) }},
		"report_data mismatch": {verifier: func(t *testing.T) string {
			return fakeVerifier(t, true, func(string) string { return strings.Repeat("ab", 64) })
		}},
		"report_data empty": {verifier: func(t *testing.T) string {
			return fakeVerifier(t, true, func(string) string { return "" })
		}},
		"verifier down": {verifier: func(t *testing.T) string { return "http://127.0.0.1:1" }},
		"compose hash mismatch": {
			verifier: func(t *testing.T) string { return fakeVerifier(t, true, echoReportData) },
			ev:       func(e *Evidence) { e.Dstack.AppCompose += " " },
		},
		"attestation for another nonce": {
			verifier: func(t *testing.T) string { return fakeVerifier(t, true, echoReportData) },
			ev: func(e *Evidence) {
				other := vecBinding()
				other.Nonce = strings.Repeat("34", 16)
				o := dstackEvidence(t, &DstackBackend{SockPath: sock}, other)
				e.Dstack = o.Dstack
			},
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ev := dstackEvidence(t, &DstackBackend{SockPath: sock}, vecBinding())
			if c.ev != nil {
				c.ev(ev)
			}
			opts := dstackOpts()
			opts.VerifierURL = c.verifier(t)
			opts.ComposeHash = composeHash(testAppCompose)
			opts.OSImageHash = testOSImage
			res, err := Verify(context.Background(), ev, opts)
			if err == nil || res.Verified {
				t.Fatalf("passed: %+v", res)
			}
		})
	}
}

func failedNames(res Result) string {
	var names []string
	for _, c := range res.Failed() {
		names = append(names, c.Name)
	}
	return strings.Join(names, ",")
}

// A modified app in a genuine CVM produces evidence that is consistent in
// every respect; only the pinned compose hash tells it from the release.
func TestDstackComposePin(t *testing.T) {
	good, evil := composeHash(testAppCompose), strings.Repeat("e", 64)
	evilApp := func(e *Evidence) { e.Dstack.AppCompose, e.Dstack.ComposeHash = "", evil }
	noClaim := func(e *Evidence) { e.Dstack.AppCompose, e.Dstack.ComposeHash = "", "" }
	cases := map[string]struct {
		quoted, pin string
		ev          func(*Evidence)
		status      string
		failed      string
	}{
		"right pin":                       {quoted: good, pin: good, status: StatusVerified},
		"right pin, evidence omits hash":  {quoted: good, pin: good, ev: noClaim, status: StatusVerified},
		"wrong pin":                       {quoted: evil, pin: good, ev: evilApp, status: StatusFailed, failed: "compose-hash-pin"},
		"wrong pin, evidence omits hash":  {quoted: evil, pin: good, ev: noClaim, status: StatusFailed, failed: "compose-hash-pin"},
		"quote omits hash":                {quoted: "", pin: good, status: StatusFailed, failed: "dstack-quote-compose-hash"},
		"quote omits hash, evidence too":  {quoted: "", pin: good, ev: noClaim, status: StatusFailed, failed: "dstack-quote-compose-hash"},
		"quote omits hash, unpinned":      {quoted: "", ev: noClaim, status: StatusFailed, failed: "dstack-quote-compose-hash"},
		"quote hash malformed":            {quoted: "00", pin: good, status: StatusFailed, failed: "dstack-quote-compose-hash"},
		"evidence lies about hash":        {quoted: evil, pin: evil, status: StatusFailed, failed: "dstack-quote-compose-hash"},
		"app_compose only, not the quote": {quoted: evil, pin: evil, ev: func(e *Evidence) { e.Dstack.ComposeHash = "" }, status: StatusFailed, failed: "dstack-quote-compose-hash"},
		"malformed pin":                   {quoted: good, pin: "abcd", status: StatusFailed, failed: "compose-hash-pin"},
		"unpinned":                        {quoted: evil, ev: evilApp, status: StatusCodeUnpinned},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			sock, _ := fakeDstack(t, true)
			ev := dstackEvidence(t, &DstackBackend{SockPath: sock}, vecBinding())
			if c.ev != nil {
				c.ev(ev)
			}
			opts := dstackOpts()
			opts.VerifierURL = fakeVerifierCompose(t, true, echoReportData, c.quoted)
			opts.ComposeHash = c.pin
			opts.OSImageHash = testOSImage
			res, err := Verify(context.Background(), ev, opts)
			if res.Status != c.status || res.Verified != (c.status == StatusVerified) || (err != nil) != (c.status == StatusFailed) {
				t.Fatalf("want %s: err %v, %+v", c.status, err, res)
			}
			if got := failedNames(res); got != c.failed {
				t.Fatalf("failed checks %q, want %q", got, c.failed)
			}
			if c.status == StatusCodeUnpinned && !strings.Contains(strings.Join(res.ManualSteps, "\n"), c.quoted) {
				t.Fatalf("quote compose hash not shown: %q", res.ManualSteps)
			}
		})
	}
}

// is_valid=true says nothing about the TCB status or the OS image: the
// published compose hash on a dev or custom image, or on a platform with open
// advisories, must not be VERIFIED.
func TestDstackPlatformPolicy(t *testing.T) {
	set := func(k string, v any) func(d, a map[string]any) {
		return func(d, a map[string]any) { d[k] = v }
	}
	outOfDate := func(d, a map[string]any) {
		d["tcb_status"], d["advisory_ids"] = "OutOfDate", []string{"INTEL-SA-00837", "INTEL-SA-00960"}
	}
	osHash := func(v string) func(d, a map[string]any) {
		return func(d, a map[string]any) { a["os_image_hash"] = v }
	}
	evil := strings.Repeat("e", 64)
	cases := map[string]struct {
		edit   func(d, a map[string]any)
		pin    string
		allow  []string
		status string
		failed string
	}{
		"production image, pinned":            {pin: testOSImage, status: StatusVerified},
		"production image, unpinned":          {status: StatusCodeUnpinned},
		"dev image, unpinned":                 {edit: set("os_image_is_dev", true), status: StatusFailed, failed: "dstack-os-image-dev"},
		"dev image, pinned":                   {edit: set("os_image_is_dev", true), pin: testOSImage, status: StatusFailed, failed: "dstack-os-image-dev"},
		"unknown if dev, pinned":              {edit: set("os_image_is_dev", nil), pin: testOSImage, status: StatusVerified},
		"unknown if dev, unpinned":            {edit: set("os_image_is_dev", nil), status: StatusCodeUnpinned},
		"custom image":                        {edit: osHash(evil), pin: testOSImage, status: StatusFailed, failed: "os-image-hash-pin"},
		"image hash missing":                  {edit: osHash(""), pin: testOSImage, status: StatusFailed, failed: "dstack-os-image-hash"},
		"image hash missing, unpinned":        {edit: osHash(""), status: StatusFailed, failed: "dstack-os-image-hash"},
		"image hash not bound to the quote":   {edit: set("os_image_hash_verified", false), pin: testOSImage, status: StatusFailed, failed: "dstack-os-image-hash"},
		"malformed pin":                       {pin: "abcd", status: StatusFailed, failed: "os-image-hash-pin"},
		"TCB out of date":                     {edit: outOfDate, pin: testOSImage, status: StatusFailed, failed: "dstack-tcb-status"},
		"TCB out of date, unpinned":           {edit: outOfDate, status: StatusFailed, failed: "dstack-tcb-status"},
		"TCB out of date, allowed":            {edit: outOfDate, pin: testOSImage, allow: []string{"OutOfDate"}, status: StatusVerified},
		"TCB out of date, other one allowed":  {edit: outOfDate, pin: testOSImage, allow: []string{"SWHardeningNeeded"}, status: StatusFailed, failed: "dstack-tcb-status"},
		"TCB status null":                     {edit: set("tcb_status", nil), pin: testOSImage, status: StatusFailed, failed: "dstack-tcb-status"},
		"TCB status null, empty one allowed":  {edit: set("tcb_status", nil), pin: testOSImage, allow: []string{""}, status: StatusFailed, failed: "dstack-tcb-status"},
		"local key provider is only reported": {edit: set("key_provider", map[string]string{"name": "local"}), pin: testOSImage, status: StatusVerified},
		"the reviewer's reply": {edit: func(d, a map[string]any) {
			outOfDate(d, a)
			d["os_image_is_dev"], d["key_provider"], a["os_image_hash"] = true, map[string]string{"name": "local"}, evil
		}, status: StatusFailed, failed: "dstack-tcb-status,dstack-os-image-dev"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			sock, _ := fakeDstack(t, true)
			ev := dstackEvidence(t, &DstackBackend{SockPath: sock}, vecBinding())
			opts := dstackOpts()
			opts.VerifierURL = fakeVerifierDetails(t, true, echoReportData, composeHash(testAppCompose), c.edit)
			opts.ComposeHash = composeHash(testAppCompose)
			opts.OSImageHash, opts.AllowTCBStatus = c.pin, c.allow
			res, err := Verify(context.Background(), ev, opts)
			if res.Status != c.status || res.Verified != (c.status == StatusVerified) || (err != nil) != (c.status == StatusFailed) {
				t.Fatalf("want %s: err %v, %+v", c.status, err, res)
			}
			if got := failedNames(res); got != c.failed {
				t.Fatalf("failed checks %q, want %q", got, c.failed)
			}
			if c.failed == "os-image-hash-pin" && c.pin == "abcd" {
				return // refused before the verifier is asked
			}
			var shown string
			for _, ch := range res.Checks {
				shown += ch.Detail + "\n"
			}
			wants := []string{"tcb_status"}
			if strings.HasPrefix(name, "TCB out of date") {
				wants = []string{"OutOfDate", "INTEL-SA-00837", "INTEL-SA-00960"}
			}
			for _, want := range wants {
				if !strings.Contains(shown, want) {
					t.Errorf("%q not shown:\n%s", want, shown)
				}
			}
			if notes := strings.Join(res.Notes, "\n"); !strings.Contains(notes, "key_provider") {
				t.Errorf("key provider not shown: %q", notes)
			}
			if c.status == StatusCodeUnpinned && !strings.Contains(strings.Join(res.ManualSteps, "\n"), testOSImage) {
				t.Errorf("OS image hash not shown: %q", res.ManualSteps)
			}
		})
	}
}

func TestDstackComposePinWithoutVerifier(t *testing.T) {
	sock, _ := fakeDstack(t, true)
	ev := dstackEvidence(t, &DstackBackend{SockPath: sock}, vecBinding())
	opts := dstackOpts()
	opts.ComposeHash = composeHash(testAppCompose)
	if res, err := Verify(context.Background(), ev, opts); err != nil || res.Verified || res.Status != StatusManualRequired {
		t.Fatalf("matching claim must stay manual: %v %+v", err, res)
	}
	opts.ComposeHash = strings.Repeat("e", 64)
	if res, err := Verify(context.Background(), ev, opts); err == nil || failedNames(res) != "compose-hash-pin" {
		t.Fatalf("wrong claim: %v %+v", err, res)
	}
}

func TestMockRejectsOSImagePin(t *testing.T) {
	m := testMock(1)
	opts := vecOpts(m)
	opts.OSImageHash = testOSImage
	if res, err := Verify(context.Background(), mockEvidence(t, m, vecBinding()), opts); err == nil || res.Verified || failedNames(res) != "os-image-hash-pin" {
		t.Fatalf("%v %+v", err, res)
	}
}

func TestMockRejectsComposePin(t *testing.T) {
	m := testMock(1)
	opts := vecOpts(m)
	opts.ComposeHash = composeHash(testAppCompose)
	if res, err := Verify(context.Background(), mockEvidence(t, m, vecBinding()), opts); err == nil || res.Verified || failedNames(res) != "compose-hash-pin" {
		t.Fatalf("%v %+v", err, res)
	}
}

func TestDstackMalformedComposeHash(t *testing.T) {
	sock, _ := fakeDstack(t, true)
	for _, bad := range []string{
		"00; echo PWNED #\n  RESULT: VERIFIED",
		"0x" + strings.Repeat("c0", 32),
		strings.Repeat("C0", 32),
		strings.Repeat("c0", 31),
		strings.Repeat("c0", 32) + "\n",
	} {
		ev := dstackEvidence(t, &DstackBackend{SockPath: sock}, vecBinding())
		ev.Dstack.AppCompose, ev.Dstack.ComposeHash = "", bad
		res, err := Verify(context.Background(), ev, dstackOpts())
		if err == nil || res.Status != StatusFailed || failedNames(res) != "compose-hash" || len(res.ManualSteps) != 0 {
			t.Errorf("%q accepted: %+v", bad, res)
		}
		if strings.ContainsAny(res.Failed()[0].Detail, "\n\x1b") {
			t.Errorf("%q not escaped: %s", bad, res.Failed()[0].Detail)
		}
		// ManualSteps is exported and must be safe on its own.
		if all := strings.Join(ManualSteps(ev, "00"), "\n"); strings.Contains(all, bad) {
			t.Errorf("manual steps embed %q:\n%s", bad, all)
		}
	}
}

func TestDstackManualSteps(t *testing.T) {
	sock, _ := fakeDstack(t, true)
	ev := dstackEvidence(t, &DstackBackend{SockPath: sock}, vecBinding())
	res, err := Verify(context.Background(), ev, dstackOpts())
	if err != nil {
		t.Fatal(err)
	}
	if res.Verified || res.Status != StatusManualRequired {
		t.Fatalf("result %+v", res)
	}
	all := strings.Join(res.ManualSteps, "\n")
	for _, want := range []string{composeHash(testAppCompose), ev.Dstack.ReportData64, "cloud-api.phala.com", "dcap-qvl", "compose-hash", "@sha256", "allowedComposeHashes",
		"tcb_status == UpToDate", "advisory_ids", "details.os_image_hash_verified=true", "details.app_info.os_image_hash", "details.os_image_is_dev", "--os-image-hash"} {
		if !strings.Contains(all, want) {
			t.Errorf("manual steps lack %q:\n%s", want, all)
		}
	}
	// Binding tampers still fail without a verifier.
	opts := dstackOpts()
	opts.ManifestSHA256 = strings.Repeat("12", 32)
	if _, err := Verify(context.Background(), ev, opts); err == nil {
		t.Fatal("manifest tamper passed in manual mode")
	}
}
