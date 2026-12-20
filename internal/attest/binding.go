// Package attest produces and verifies the gateway's attestation evidence.
//
// The evidence binds the following values into the TEE quote's report_data:
//
//	report_data = sha256(JCS{manifest_sha256, tls_spki_sha256 | onion_pubkey_sha256, nonce, [lunar_pubkey_sha256]})
//
// where JCS is the RFC 8785 canonical JSON of an object whose members are all
// strings. A verifier that recomputes report_data from its own copy of the
// manifest, the endpoint key it actually observed and the nonce it just sent
// learns that the quoted machine serves that manifest behind that key, now.
package attest

import (
	"bytes"
	"crypto/sha256"
	"crypto/sha3"
	"crypto/x509"
	"encoding/base32"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
)

// Nonce length bounds, in bytes (the nonce travels as lowercase hex).
const (
	MinNonceBytes = 16
	MaxNonceBytes = 64
)

// Binding is the set of values hashed into report_data.
// Exactly one of TLSSPKISHA256 and OnionPubkeySHA256 is set.
type Binding struct {
	ManifestSHA256    string `json:"manifest_sha256"`
	TLSSPKISHA256     string `json:"tls_spki_sha256,omitempty"`
	OnionPubkeySHA256 string `json:"onion_pubkey_sha256,omitempty"`
	LunarPubkeySHA256 string `json:"lunar_pubkey_sha256,omitempty"`
	Nonce             string `json:"nonce"`
}

// Validate checks that the binding is complete and canonical: lowercase hex
// everywhere, 32-byte digests, a nonce within bounds and exactly one endpoint
// key.
func (b Binding) Validate() error {
	if err := checkDigest("manifest_sha256", b.ManifestSHA256); err != nil {
		return err
	}
	if b.LunarPubkeySHA256 != "" {
		if err := checkDigest("lunar_pubkey_sha256", b.LunarPubkeySHA256); err != nil {
			return err
		}
	}
	switch {
	case b.TLSSPKISHA256 != "" && b.OnionPubkeySHA256 != "":
		return errors.New("binding: both tls_spki_sha256 and onion_pubkey_sha256 are set; exactly one is allowed")
	case b.TLSSPKISHA256 == "" && b.OnionPubkeySHA256 == "":
		return errors.New("binding: neither tls_spki_sha256 nor onion_pubkey_sha256 is set; exactly one is required")
	case b.TLSSPKISHA256 != "":
		if err := checkDigest("tls_spki_sha256", b.TLSSPKISHA256); err != nil {
			return err
		}
	default:
		if err := checkDigest("onion_pubkey_sha256", b.OnionPubkeySHA256); err != nil {
			return err
		}
	}
	if err := ValidateNonce(b.Nonce); err != nil {
		return fmt.Errorf("binding: %w", err)
	}
	return nil
}

// CanonicalJSON returns the RFC 8785 (JCS) serialisation of the binding:
// members sorted by key, no insignificant whitespace, empty endpoint keys
// omitted. Every member is a string, so JCS reduces to key sorting plus the
// JCS string escaping rules.
func (b Binding) CanonicalJSON() []byte {
	m := map[string]string{
		"manifest_sha256": b.ManifestSHA256,
		"nonce":           b.Nonce,
	}
	if b.TLSSPKISHA256 != "" {
		m["tls_spki_sha256"] = b.TLSSPKISHA256
	}
	if b.OnionPubkeySHA256 != "" {
		m["onion_pubkey_sha256"] = b.OnionPubkeySHA256
	}
	if b.LunarPubkeySHA256 != "" {
		m["lunar_pubkey_sha256"] = b.LunarPubkeySHA256
	}
	return canonicalStringObject(m)
}

// lunarPubkeySHA256 hashes the raw 32-byte X25519 receiver key, not its hex text.
func lunarPubkeySHA256(pub string) (string, error) {
	if len(pub) != 64 || !isLowerHex(pub) || pub == strings.Repeat("0", 64) {
		return "", errors.New("lunar_pubkey: want a nonzero 32-byte key in lowercase hex")
	}
	raw, _ := hex.DecodeString(pub)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// ReportData is sha256 of the binding's canonical JSON.
func ReportData(b Binding) [32]byte {
	return sha256.Sum256(b.CanonicalJSON())
}

// Pad64 zero-pads a 32-byte report_data to the 64-byte TDX report_data field.
func Pad64(rd [32]byte) [64]byte {
	var out [64]byte
	copy(out[:], rd[:])
	return out
}

// canonicalStringObject serialises a string-to-string map per RFC 8785.
// JCS sorts keys by their UTF-16 code units; for the ASCII keys used here
// that equals byte order, and we sort UTF-16 units to stay exact anyway.
func canonicalStringObject(m map[string]string) []byte {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return utf16Less(keys[i], keys[j]) })
	var sb strings.Builder
	sb.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			sb.WriteByte(',')
		}
		writeJCSString(&sb, k)
		sb.WriteByte(':')
		writeJCSString(&sb, m[k])
	}
	sb.WriteByte('}')
	return []byte(sb.String())
}

func utf16Less(a, b string) bool {
	ua, ub := toUTF16(a), toUTF16(b)
	for i := 0; i < len(ua) && i < len(ub); i++ {
		if ua[i] != ub[i] {
			return ua[i] < ub[i]
		}
	}
	return len(ua) < len(ub)
}

func toUTF16(s string) []uint16 {
	out := make([]uint16, 0, len(s))
	for _, r := range s {
		if r >= 0x10000 {
			r -= 0x10000
			out = append(out, uint16(0xD800+(r>>10)), uint16(0xDC00+(r&0x3FF)))
			continue
		}
		out = append(out, uint16(r))
	}
	return out
}

// writeJCSString writes s as a JSON string per RFC 8785 §3.2.2.2: only '"',
// '\\' and control characters are escaped; no HTML escaping, no escaping of
// non-ASCII.
func writeJCSString(sb *strings.Builder, s string) {
	const hexdigits = "0123456789abcdef"
	sb.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			sb.WriteString(`\"`)
		case '\\':
			sb.WriteString(`\\`)
		case '\b':
			sb.WriteString(`\b`)
		case '\f':
			sb.WriteString(`\f`)
		case '\n':
			sb.WriteString(`\n`)
		case '\r':
			sb.WriteString(`\r`)
		case '\t':
			sb.WriteString(`\t`)
		default:
			if r < 0x20 {
				sb.WriteString(`\u00`)
				sb.WriteByte(hexdigits[r>>4])
				sb.WriteByte(hexdigits[r&0xF])
				continue
			}
			sb.WriteRune(r)
		}
	}
	sb.WriteByte('"')
}

// ValidateNonce accepts only lowercase hex encoding 16 to 64 bytes.
func ValidateNonce(nonce string) error {
	if nonce == "" {
		return errors.New("nonce: empty")
	}
	if !isLowerHex(nonce) {
		return errors.New("nonce: must be lowercase hex")
	}
	if len(nonce)%2 != 0 {
		return errors.New("nonce: odd number of hex digits")
	}
	n := len(nonce) / 2
	if n < MinNonceBytes || n > MaxNonceBytes {
		return fmt.Errorf("nonce: %d bytes, want %d to %d", n, MinNonceBytes, MaxNonceBytes)
	}
	return nil
}

func checkDigest(name, v string) error {
	if v == "" {
		return fmt.Errorf("binding: %s is empty", name)
	}
	if !isLowerHex(v) {
		return fmt.Errorf("binding: %s must be lowercase hex", name)
	}
	if len(v) != 64 {
		return fmt.Errorf("binding: %s must be 32 bytes (64 hex digits), got %d digits", name, len(v))
	}
	return nil
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// HashFile returns the lowercase hex sha256 of a file's raw bytes.
func HashFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// SPKISHA256 is the lowercase hex sha256 of a certificate's DER
// SubjectPublicKeyInfo (the same value HPKP-style pins use).
func SPKISHA256(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}

// SPKIFromPEMFile reads the first CERTIFICATE block of a PEM file and returns
// its SPKI sha256.
func SPKIFromPEMFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	for {
		var blk *pem.Block
		blk, data = pem.Decode(data)
		if blk == nil {
			return "", fmt.Errorf("%s: no CERTIFICATE block", path)
		}
		if blk.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			return "", fmt.Errorf("%s: %w", path, err)
		}
		return SPKISHA256(cert), nil
	}
}

// OnionPubkeySHA256 is the lowercase hex sha256 of a raw 32-byte ed25519
// onion service public key.
func OnionPubkeySHA256(pub []byte) (string, error) {
	if len(pub) != 32 {
		return "", fmt.Errorf("onion pubkey: %d bytes, want 32", len(pub))
	}
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:]), nil
}

// torPubkeyHeader prefixes Tor's hs_ed25519_public_key file (32-byte header).
const torPubkeyHeader = "== ed25519v1-public: type0 =="

// ReadOnionPubkeyFile reads an onion service public key: either 32 raw bytes
// or Tor's hs_ed25519_public_key file (32-byte header, then the key).
func ReadOnionPubkeyFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	switch {
	case len(data) == 32:
		return data, nil
	case len(data) == 64 && strings.HasPrefix(string(data), torPubkeyHeader):
		return data[32:], nil
	default:
		return nil, fmt.Errorf("%s: want 32 raw bytes or a 64-byte Tor hs_ed25519_public_key file, got %d bytes", path, len(data))
	}
}

const (
	onionVersion = 3
	// onionLabelLen is the base32 length of pubkey(32) | checksum(2) | version(1).
	onionLabelLen = 56
)

var onionBase32 = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

func onionChecksum(pub []byte) []byte {
	h := sha3.New256()
	h.Write([]byte(".onion checksum"))
	h.Write(pub)
	h.Write([]byte{onionVersion})
	return h.Sum(nil)[:2]
}

// OnionAddress is the v3 .onion address of a raw ed25519 onion service public
// key (Tor rend-spec-v3, "Encoding onion addresses").
func OnionAddress(pub []byte) (string, error) {
	if len(pub) != 32 {
		return "", fmt.Errorf("onion pubkey: %d bytes, want 32", len(pub))
	}
	raw := append(append(append([]byte{}, pub...), onionChecksum(pub)...), onionVersion)
	return onionBase32.EncodeToString(raw) + ".onion", nil
}

// IsOnionHost reports whether host (without a port) is under .onion.
func IsOnionHost(host string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSuffix(host, ".")), ".onion")
}

// OnionPubkeyFromHost decodes the service public key out of a v3 .onion host
// name. Subdomains are ignored, as Tor does.
func OnionPubkeyFromHost(host string) ([]byte, error) {
	if !IsOnionHost(host) {
		return nil, fmt.Errorf("%q is not a .onion host", host)
	}
	label := strings.TrimSuffix(strings.ToLower(strings.TrimSuffix(host, ".")), ".onion")
	label = label[strings.LastIndexByte(label, '.')+1:]
	if len(label) != onionLabelLen {
		return nil, fmt.Errorf("%q is not a v3 .onion address: %d characters, want %d", host, len(label), onionLabelLen)
	}
	raw, err := onionBase32.DecodeString(label)
	if err != nil || len(raw) != 35 {
		return nil, fmt.Errorf("%q is not a v3 .onion address: bad base32", host)
	}
	if raw[34] != onionVersion || !bytes.Equal(raw[32:34], onionChecksum(raw[:32])) {
		return nil, fmt.Errorf("%q is not a v3 .onion address: bad version or checksum", host)
	}
	return raw[:32], nil
}
