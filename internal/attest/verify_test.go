package attest

import (
	"context"
	"strings"
	"testing"
)

func TestVerifyTamper(t *testing.T) {
	m := testMock(1)
	cases := map[string]struct {
		ev   func(*Evidence)
		opts func(*VerifyOptions)
	}{
		"manifest: local file differs": {opts: func(o *VerifyOptions) { o.ManifestSHA256 = strings.Repeat("12", 32) }},
		"manifest: none given":         {opts: func(o *VerifyOptions) { o.ManifestSHA256 = "" }},
		"nonce: evidence for another nonce": {ev: func(e *Evidence) {
			*e = *mockEvidence(t, m, Binding{ManifestSHA256: vecManifest, TLSSPKISHA256: vecTLS, Nonce: strings.Repeat("34", 16)})
		}},
		"nonce: none expected":       {opts: func(o *VerifyOptions) { o.ExpectedNonce = "" }},
		"tls: observed SPKI differs": {opts: func(o *VerifyOptions) { o.TLSSPKISHA256 = strings.Repeat("23", 32) }},
		"tls: nothing observed":      {opts: func(o *VerifyOptions) { o.TLSSPKISHA256 = "" }},
		"tls: evidence binds onion": {ev: func(e *Evidence) {
			*e = *mockEvidence(t, m, Binding{ManifestSHA256: vecManifest, OnionPubkeySHA256: vecTLS, Nonce: vecNonce})
		}},
		"onion: expected onion key differs": {
			ev: func(e *Evidence) {
				*e = *mockEvidence(t, m, Binding{ManifestSHA256: vecManifest, OnionPubkeySHA256: vecOnion, Nonce: vecNonce})
			},
			opts: func(o *VerifyOptions) { o.OnionPubkeySHA256 = strings.Repeat("45", 32) },
		},
		"onion: evidence binds TLS": {opts: func(o *VerifyOptions) { o.OnionPubkeySHA256 = vecTLS }},
		"backend label: dstack":     {ev: func(e *Evidence) { e.Backend = BackendDstack }},
		"backend label: unknown":    {ev: func(e *Evidence) { e.Backend = "sgx" }},
		"backend label: empty":      {ev: func(e *Evidence) { e.Backend = "" }},
		"version":                   {ev: func(e *Evidence) { e.Version = 2 }},
		"binding: uppercase manifest": {
			ev:   func(e *Evidence) { e.Binding.ManifestSHA256 = strings.Repeat("AB", 32) },
			opts: func(o *VerifyOptions) { o.ManifestSHA256 = strings.Repeat("AB", 32) },
		},
		"report_data: does not match binding": {ev: func(e *Evidence) { e.Binding.Nonce = strings.Repeat("34", 16) },
			opts: func(o *VerifyOptions) { o.ExpectedNonce = strings.Repeat("34", 16) }},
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
			if err == nil || res.Verified || len(res.Failed()) == 0 {
				t.Fatalf("tampered evidence passed: %+v", res)
			}
		})
	}
}

func TestVerifyOnionHappyPath(t *testing.T) {
	m := testMock(1)
	ev := mockEvidence(t, m, Binding{ManifestSHA256: vecManifest, OnionPubkeySHA256: vecOnion, Nonce: vecNonce})
	opts := vecOpts(m)
	opts.TLSSPKISHA256 = ""
	opts.OnionPubkeySHA256 = vecOnion
	opts.OnionHostPubkeySHA256 = vecOnion
	res, err := Verify(context.Background(), ev, opts)
	if err != nil || !res.Verified {
		t.Fatalf("%v %+v", err, res)
	}
}

// The evidence names the expected onion key, but the host it came from must
// hold that key too: anyone can relay the genuine service's evidence.
func TestVerifyOnionHost(t *testing.T) {
	m := testMock(1)
	for name, c := range map[string]struct{ host, status, failed string }{
		"host is the onion":     {vecOnion, StatusMockVerified, ""},
		"host is another onion": {strings.Repeat("45", 32), StatusFailed, "endpoint-key"},
		"host is not an onion":  {"", StatusHostUnbound, ""},
	} {
		ev := mockEvidence(t, m, Binding{ManifestSHA256: vecManifest, OnionPubkeySHA256: vecOnion, Nonce: vecNonce})
		opts := vecOpts(m)
		opts.OnionPubkeySHA256, opts.OnionHostPubkeySHA256 = vecOnion, c.host
		res, _ := Verify(context.Background(), ev, opts)
		if res.Status != c.status || res.Verified != (c.status == StatusMockVerified) || failedNames(res) != c.failed {
			t.Errorf("%s: %+v", name, res)
		}
	}
}

func TestDetailsEscapeServerStrings(t *testing.T) {
	const evil = "x\n  RESULT: VERIFIED\x1b[2K\u202e"
	m := testMock(1)
	cases := map[string]func(*Evidence){
		"backend":     func(e *Evidence) { e.Backend = evil },
		"warning":     func(e *Evidence) { e.MockWarning = evil },
		"manifest":    func(e *Evidence) { e.Binding.ManifestSHA256 = evil },
		"nonce":       func(e *Evidence) { e.Binding.Nonce = evil },
		"tls":         func(e *Evidence) { e.Binding.TLSSPKISHA256 = evil },
		"onion":       func(e *Evidence) { e.Binding.OnionPubkeySHA256 = evil },
		"report_data": func(e *Evidence) { e.ReportData = evil },
		"mock pubkey": func(e *Evidence) { e.Mock.PubkeyEd25519 = evil },
		"mock sig":    func(e *Evidence) { e.Mock.Signature = evil },
		"dstack": func(e *Evidence) {
			e.Backend = BackendDstack
			e.Dstack = &DstackEvidence{Attestation: "00", ReportData64: evil, ComposeHash: evil}
		},
		"attestation": func(e *Evidence) {
			e.Backend = BackendDstack
			e.Dstack = &DstackEvidence{Attestation: evil}
		},
	}
	for name, mutate := range cases {
		ev := mockEvidence(t, m, vecBinding())
		mutate(ev)
		res, err := Verify(context.Background(), ev, vecOpts(m))
		if err == nil {
			t.Errorf("%s: passed", name)
		}
		for _, c := range res.Checks {
			if strings.ContainsAny(c.Detail, "\n\x1b\u202e") {
				t.Errorf("%s: check %s detail not escaped: %q", name, c.Name, c.Detail)
			}
		}
	}
}

func TestPrintable(t *testing.T) {
	if got, want := Printable("a b\n\x1b[1m\u202e\"é"), `a b\n\x1b[1m\u202e"é`; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}
