package attest

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var (
	vecManifest = strings.Repeat("11", 32)
	vecTLS      = strings.Repeat("22", 32)
	vecNonce    = strings.Repeat("33", 16)
	vecOnion    = strings.Repeat("44", 32)
)

func TestBindingVectorTLS(t *testing.T) {
	b := Binding{ManifestSHA256: vecManifest, TLSSPKISHA256: vecTLS, Nonce: vecNonce}
	if err := b.Validate(); err != nil {
		t.Fatal(err)
	}
	want := `{"manifest_sha256":"` + vecManifest + `","nonce":"` + vecNonce + `","tls_spki_sha256":"` + vecTLS + `"}`
	if got := string(b.CanonicalJSON()); got != want {
		t.Fatalf("canonical JSON\n got %s\nwant %s", got, want)
	}
	rd := ReportData(b)
	if got := hex.EncodeToString(rd[:]); got != "9bccca946621fc9cfaabdd9c7120ce6493d9d9475b1d8063c441a2dff464fd78" {
		t.Fatalf("report_data = %s", got)
	}
	p := Pad64(rd)
	if !bytes.Equal(p[:32], rd[:]) || !bytes.Equal(p[32:], make([]byte, 32)) {
		t.Fatalf("Pad64 = %x", p)
	}
}

func TestBindingVectorOnion(t *testing.T) {
	b := Binding{ManifestSHA256: vecManifest, OnionPubkeySHA256: vecOnion, Nonce: vecNonce}
	if err := b.Validate(); err != nil {
		t.Fatal(err)
	}
	want := `{"manifest_sha256":"` + vecManifest + `","nonce":"` + vecNonce + `","onion_pubkey_sha256":"` + vecOnion + `"}`
	if got := string(b.CanonicalJSON()); got != want {
		t.Fatalf("canonical JSON\n got %s\nwant %s", got, want)
	}
	rd := ReportData(b)
	if got := hex.EncodeToString(rd[:]); got != "cd893d6f7b8366d95d5fd08b54db868f364c8064753bafe5fd64a10847acc8a4" {
		t.Fatalf("report_data = %s", got)
	}
}

func TestBindingKeyOrderIndependentOfInput(t *testing.T) {
	a := canonicalStringObject(map[string]string{"z": "1", "a": "2", "nonce": "3", "manifest_sha256": "4"})
	for i := 0; i < 20; i++ { // map iteration order is randomised
		b := canonicalStringObject(map[string]string{"manifest_sha256": "4", "nonce": "3", "a": "2", "z": "1"})
		if !bytes.Equal(a, b) {
			t.Fatalf("%s != %s", a, b)
		}
	}
	if want := `{"a":"2","manifest_sha256":"4","nonce":"3","z":"1"}`; string(a) != want {
		t.Fatalf("got %s want %s", a, want)
	}
	// JCS sorts by UTF-16 code units: U+FB33 (BMP) sorts after U+1F600 (surrogates 0xD83D...).
	got := string(canonicalStringObject(map[string]string{"\uFB33": "x", "\U0001F600": "y"}))
	if want := `{"` + "\U0001F600" + `":"y","` + "\uFB33" + `":"x"}`; got != want {
		t.Fatalf("utf16 order: got %q want %q", got, want)
	}
}

func TestBindingNoHTMLEscaping(t *testing.T) {
	got := string(canonicalStringObject(map[string]string{"k": "<a&b>\"\\\n\x01é"}))
	want := `{"k":"<a&b>\"\\\n\u0001é"}`
	if got != want {
		t.Fatalf("got %s want %s", got, want)
	}
}

func TestBindingValidate(t *testing.T) {
	ok := Binding{ManifestSHA256: vecManifest, TLSSPKISHA256: vecTLS, Nonce: vecNonce}
	cases := map[string]func(*Binding){
		"both endpoint keys":    func(b *Binding) { b.OnionPubkeySHA256 = vecOnion },
		"neither endpoint key":  func(b *Binding) { b.TLSSPKISHA256 = "" },
		"uppercase manifest":    func(b *Binding) { b.ManifestSHA256 = strings.Repeat("AB", 32) },
		"short manifest":        func(b *Binding) { b.ManifestSHA256 = vecManifest[:62] },
		"empty manifest":        func(b *Binding) { b.ManifestSHA256 = "" },
		"non-hex tls":           func(b *Binding) { b.TLSSPKISHA256 = strings.Repeat("zz", 32) },
		"long tls":              func(b *Binding) { b.TLSSPKISHA256 = vecTLS + "00" },
		"bad nonce":             func(b *Binding) { b.Nonce = "00" },
		"html in nonce":         func(b *Binding) { b.Nonce = "<script>" + vecNonce },
		"short onion with none": func(b *Binding) { b.TLSSPKISHA256 = ""; b.OnionPubkeySHA256 = "44" },
	}
	for name, mut := range cases {
		b := ok
		mut(&b)
		if err := b.Validate(); err == nil {
			t.Errorf("%s: Validate passed", name)
		}
	}
}

func TestBindingValidateNonce(t *testing.T) {
	cases := []struct {
		name  string
		nonce string
		ok    bool
	}{
		{"empty", "", false},
		{"odd length", strings.Repeat("a", 33), false},
		{"non-hex", strings.Repeat("g", 32), false},
		{"uppercase", strings.Repeat("AB", 16), false},
		{"8 bytes", strings.Repeat("ab", 8), false},
		{"15 bytes", strings.Repeat("ab", 15), false},
		{"16 bytes", strings.Repeat("ab", 16), true},
		{"32 bytes", strings.Repeat("0f", 32), true},
		{"64 bytes", strings.Repeat("01", 64), true},
		{"65 bytes", strings.Repeat("01", 65), false},
		{"128 bytes", strings.Repeat("01", 128), false},
		{"space", " " + strings.Repeat("ab", 16), false},
	}
	for _, c := range cases {
		err := ValidateNonce(c.nonce)
		if (err == nil) != c.ok {
			t.Errorf("%s: ValidateNonce(%q) err=%v, want ok=%v", c.name, c.nonce, err, c.ok)
		}
	}
}

func TestBindingHelpers(t *testing.T) {
	dir := t.TempDir()
	mf := filepath.Join(dir, "m.json")
	if err := os.WriteFile(mf, []byte(`{"a":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := HashFile(mf)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(`{"a":1}`))
	if h != hex.EncodeToString(sum[:]) {
		t.Fatalf("HashFile = %s", h)
	}

	certPEM, cert := testCert(t)
	cf := filepath.Join(dir, "c.pem")
	if err := os.WriteFile(cf, append([]byte("-----BEGIN EC PRIVATE KEY-----\nAAAA\n-----END EC PRIVATE KEY-----\n"), certPEM...), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := SPKIFromPEMFile(cf)
	if err != nil {
		t.Fatal(err)
	}
	spki := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	if got != hex.EncodeToString(spki[:]) || got != SPKISHA256(cert) {
		t.Fatalf("SPKIFromPEMFile = %s", got)
	}

	pub := bytes.Repeat([]byte{7}, 32)
	raw := filepath.Join(dir, "raw")
	tor := filepath.Join(dir, "hs_ed25519_public_key")
	os.WriteFile(raw, pub, 0o600)
	hdr := make([]byte, 32)
	copy(hdr, torPubkeyHeader)
	os.WriteFile(tor, append(hdr, pub...), 0o600)
	for _, p := range []string{raw, tor} {
		k, err := ReadOnionPubkeyFile(p)
		if err != nil || !bytes.Equal(k, pub) {
			t.Fatalf("ReadOnionPubkeyFile(%s) = %x, %v", p, k, err)
		}
	}
	if _, err := OnionPubkeySHA256(pub[:31]); err == nil {
		t.Fatal("31-byte onion key accepted")
	}
}

// testCert returns a fresh self-signed ECDSA certificate for 127.0.0.1.
func testCert(t *testing.T) ([]byte, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "attest-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), cert
}

func TestOnionAddress(t *testing.T) {
	// The Tor Project's own v3 address, an independent vector for the
	// checksum and the base32 alphabet.
	const tor = "2gzyxa5ihm7nsggfxnu52rck2vv4rvmdlkiu3zzui5du4xyclen53wid.onion"
	pub, err := OnionPubkeyFromHost(tor)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := OnionAddress(pub); err != nil || got != tor {
		t.Fatalf("round trip %q, %v", got, err)
	}
	for _, same := range []string{strings.ToUpper(tor), tor + ".", "www." + tor} {
		if got, err := OnionPubkeyFromHost(same); err != nil || string(got) != string(pub) {
			t.Errorf("%q: %x, %v", same, got, err)
		}
	}
	for _, bad := range []string{
		"", ".onion", "example.com", tor + ".example.com", "2gzyxa5ihm7nsggf.onion",
		"3" + tor[1:], strings.Replace(tor, "wid.onion", "wia.onion", 1), "1" + tor[1:],
	} {
		if _, err := OnionPubkeyFromHost(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := OnionAddress(pub[:31]); err == nil {
		t.Error("short key accepted")
	}
}
