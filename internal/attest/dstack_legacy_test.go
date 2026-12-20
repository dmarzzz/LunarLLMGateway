package attest

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

const (
	legacyEventLog = `[{"imr":3,"event":"compose-hash","event_payload":"00"}]`
	legacyVMConfig = `{"os_image_hash":"0505","cpu_count":24}`
)

// fakeDstack05 serves the guest agent API of dstack OS 0.5.x: no /v1 routes,
// a quote from POST /GetQuote and the app from GET /Info. eventLog is what
// /GetQuote returns as its event log.
func fakeDstack05(t *testing.T, eventLog string) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /GetQuote", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ReportData string `json:"report_data"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{
			"quote": "a77e57" + req.ReportData, "event_log": eventLog, "report_data": req.ReportData, "vm_config": legacyVMConfig,
		})
	})
	mux.HandleFunc("GET /Info", func(w http.ResponseWriter, r *http.Request) {
		tcb, _ := json.Marshal(map[string]any{"app_compose": testAppCompose, "event_log": []string{"from tcb_info"}})
		json.NewEncoder(w).Encode(map[string]any{
			"app_id": "abcd", "instance_id": "ef01", "compose_hash": composeHash(testAppCompose), "tcb_info": string(tcb),
		})
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return sock
}

// fakeVerifier05 is a dstack-verifier that accepts only the quote form of the
// request and checks that all three parts arrived.
func fakeVerifier05(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]string
		json.NewDecoder(r.Body).Decode(&req)
		if _, has := req["attestation"]; has || req["vm_config"] != legacyVMConfig || !json.Valid([]byte(req["event_log"])) ||
			!strings.Contains(req["event_log"], "compose-hash") {
			t.Errorf("verifier request %v", req)
		}
		json.NewEncoder(w).Encode(map[string]any{"is_valid": true, "reason": nil, "details": map[string]any{
			"quote_verified":         true,
			"os_image_hash_verified": true,
			"os_image_is_dev":        false,
			"os_image_version":       "0.5.15",
			"tee_variant":            "dstack-tdx",
			"report_data":            echoReportData(req["quote"]),
			"tcb_status":             "UpToDate",
			"advisory_ids":           []string{},
			"key_provider":           map[string]string{"name": "kms", "id": "00"},
			"app_info":               map[string]any{"compose_hash": composeHash(testAppCompose), "os_image_hash": testOSImage},
		}})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestDstackLegacyBackend(t *testing.T) {
	ev := dstackEvidence(t, &DstackBackend{SockPath: fakeDstack05(t, legacyEventLog)}, vecBinding())
	d := ev.Dstack
	if d.Attestation != "" || !strings.HasPrefix(d.Quote, "a77e57") || d.VMConfig != legacyVMConfig {
		t.Fatalf("dstack evidence %+v", d)
	}
	if string(d.EventLog) != legacyEventLog {
		t.Fatalf("event log %s, want the one that came with the quote", d.EventLog)
	}
	if d.ComposeHash != composeHash(testAppCompose) || d.AppCompose != testAppCompose || d.AppID != "abcd" || d.InstanceID != "ef01" {
		t.Fatalf("dstack evidence %+v", d)
	}
}

func TestDstackLegacyBackendBadEventLog(t *testing.T) {
	var rd [32]byte
	err := (&DstackBackend{SockPath: fakeDstack05(t, "not json")}).Attest(context.Background(), rd, &Evidence{})
	if err == nil {
		t.Fatal("no error")
	}
}

// The evidence reaches the verifier as JSON, so the test sends it through
// encoding and decoding first.
func TestDstackLegacyVerifierPasses(t *testing.T) {
	ev := dstackEvidence(t, &DstackBackend{SockPath: fakeDstack05(t, legacyEventLog)}, vecBinding())
	wire, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(wire), `"attestation"`) {
		t.Fatalf("quote evidence carries an attestation field: %s", wire)
	}
	var got Evidence
	if err := json.Unmarshal(wire, &got); err != nil {
		t.Fatal(err)
	}
	opts := dstackOpts()
	opts.VerifierURL = fakeVerifier05(t)
	opts.ComposeHash = composeHash(testAppCompose)
	opts.OSImageHash = testOSImage
	res, err := Verify(context.Background(), &got, opts)
	if err != nil || !res.Verified || res.Status != StatusVerified || res.Mock {
		t.Fatalf("%v %+v", err, res)
	}
}

func TestDstackEvidenceNeedsOneForm(t *testing.T) {
	for name, edit := range map[string]func(*DstackEvidence){
		"both":    func(d *DstackEvidence) { d.Attestation = d.Quote },
		"neither": func(d *DstackEvidence) { d.Quote = "" },
		"not hex": func(d *DstackEvidence) { d.Quote = "zz" },
	} {
		ev := dstackEvidence(t, &DstackBackend{SockPath: fakeDstack05(t, legacyEventLog)}, vecBinding())
		edit(ev.Dstack)
		opts := dstackOpts()
		opts.VerifierURL = fakeVerifier05(t)
		res, err := Verify(context.Background(), ev, opts)
		if err == nil || res.Verified || len(res.Failed()) != 1 || res.Failed()[0].Name != "dstack-attestation" {
			t.Errorf("%s: %v %+v", name, err, res)
		}
	}
}

func TestDstackLegacyManualSteps(t *testing.T) {
	ev := dstackEvidence(t, &DstackBackend{SockPath: fakeDstack05(t, legacyEventLog)}, vecBinding())
	steps := strings.Join(ManualSteps(ev, "00"), "\n")
	if !strings.Contains(steps, "dstack.quote") || !strings.Contains(steps, `"vm_config"`) || strings.Contains(steps, `{"attestation"`) {
		t.Fatalf("manual steps do not describe quote evidence:\n%s", steps)
	}
}
