package attest

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testMock(seedByte byte) *MockBackend {
	return &MockBackend{Priv: ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seedByte}, 32))}
}

func pubOf(m *MockBackend) ed25519.PublicKey { return m.Priv.Public().(ed25519.PublicKey) }

// mockEvidence builds evidence the way the handler does.
func mockEvidence(t *testing.T, m *MockBackend, b Binding) *Evidence {
	t.Helper()
	rd := ReportData(b)
	ev := &Evidence{Version: EvidenceVersion, Binding: b, ReportData: hex.EncodeToString(rd[:])}
	if err := m.Attest(context.Background(), rd, ev); err != nil {
		t.Fatal(err)
	}
	return ev
}

func vecBinding() Binding {
	return Binding{ManifestSHA256: vecManifest, TLSSPKISHA256: vecTLS, Nonce: vecNonce}
}

func vecOpts(m *MockBackend) VerifyOptions {
	return VerifyOptions{ExpectedNonce: vecNonce, ManifestSHA256: vecManifest, TLSSPKISHA256: vecTLS, MockPubkey: pubOf(m)}
}

func TestMockSignVerify(t *testing.T) {
	m := testMock(1)
	ev := mockEvidence(t, m, vecBinding())
	if ev.Backend != BackendMock || ev.MockWarning != MockWarningText {
		t.Fatalf("mock evidence not labelled: %+v", ev)
	}
	if !strings.HasPrefix(ev.MockWarning, "MOCK ATTESTATION - NOT A TEE") {
		t.Fatalf("mock_warning = %q", ev.MockWarning)
	}
	res, err := Verify(context.Background(), ev, vecOpts(m))
	if err != nil {
		t.Fatalf("verify: %v (%+v)", err, res.Checks)
	}
	if !res.Verified || !res.Mock || res.Status != StatusMockVerified {
		t.Fatalf("result %+v", res)
	}
}

func TestMockTamper(t *testing.T) {
	m := testMock(1)
	other := testMock(2)
	cases := map[string]struct {
		ev   func(*Evidence)
		opts func(*VerifyOptions)
	}{
		"report_data": {ev: func(e *Evidence) {
			e.ReportData = strings.Repeat("00", 32)
		}},
		"binding and report_data consistently changed": {ev: func(e *Evidence) {
			e.Binding.ManifestSHA256 = strings.Repeat("55", 32)
			rd := ReportData(e.Binding)
			e.ReportData = hex.EncodeToString(rd[:])
		}, opts: func(o *VerifyOptions) { o.ManifestSHA256 = strings.Repeat("55", 32) }},
		"signature": {ev: func(e *Evidence) {
			sig, _ := hex.DecodeString(e.Mock.Signature)
			sig[0] ^= 1
			e.Mock.Signature = hex.EncodeToString(sig)
		}},
		"signature not hex":  {ev: func(e *Evidence) { e.Mock.Signature = "zz" }},
		"pubkey pin wrong":   {opts: func(o *VerifyOptions) { o.MockPubkey = pubOf(other) }},
		"pubkey pin missing": {opts: func(o *VerifyOptions) { o.MockPubkey = nil }},
		"embedded pubkey swapped": {ev: func(e *Evidence) {
			// Re-sign with another key and advertise it: the pin must win.
			*e = *mockEvidence(t, other, e.Binding)
		}},
		"mock_warning cleared": {ev: func(e *Evidence) { e.MockWarning = "" }},
		"mock_warning edited":  {ev: func(e *Evidence) { e.MockWarning = "REAL TEE" }},
		"mock section missing": {ev: func(e *Evidence) { e.Mock = nil }},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ev := mockEvidence(t, m, vecBinding())
			opts := vecOpts(m)
			if c.ev != nil {
				c.ev(ev)
			}
			if c.opts != nil {
				c.opts(&opts)
			}
			res, err := Verify(context.Background(), ev, opts)
			if err == nil || res.Verified || res.Status != StatusFailed {
				t.Fatalf("tampered evidence verified: %+v", res)
			}
		})
	}
}

func TestMockSigningMessageDomain(t *testing.T) {
	var rd [32]byte
	msg := MockSigningMessage(rd)
	if !bytes.HasPrefix(msg, []byte("LUNAR-MOCK-ATTEST-v1\x00")) || len(msg) != 21+32 {
		t.Fatalf("message %q", msg)
	}
}

func TestMockLoadOrCreateKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "mock.key")
	k1, err := LoadOrCreateMockKey(path)
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("key mode %v", st.Mode().Perm())
	}
	k2, err := LoadOrCreateMockKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if !k1.Equal(k2) {
		t.Fatal("reloaded key differs")
	}
	bad := filepath.Join(t.TempDir(), "bad.key")
	os.WriteFile(bad, []byte("nothex"), 0o600)
	if _, err := LoadOrCreateMockKey(bad); err == nil {
		t.Fatal("bad key accepted")
	}
}
