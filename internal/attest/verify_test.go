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
	res, err := Verify(context.Background(), ev, opts)
	if err != nil || !res.Verified {
		t.Fatalf("%v %+v", err, res)
	}
}
