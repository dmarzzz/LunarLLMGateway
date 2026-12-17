package attest

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// mockDomain separates mock attestation signatures from any other use of the
// key.
const mockDomain = "LUNAR-MOCK-ATTEST-v1\x00"

// MockSigningMessage is the byte string the mock backend signs.
func MockSigningMessage(reportData [32]byte) []byte {
	msg := make([]byte, 0, len(mockDomain)+len(reportData))
	msg = append(msg, mockDomain...)
	return append(msg, reportData[:]...)
}

// MockBackend signs report_data with a local ed25519 key. It is a stand-in for
// a TEE quote on hosts without one and is labelled as such in every response.
type MockBackend struct {
	Priv ed25519.PrivateKey
}

// Name implements Backend.
func (m *MockBackend) Name() string { return BackendMock }

// PubkeyHex returns the hex public key verifiers should pin.
func (m *MockBackend) PubkeyHex() string {
	return hex.EncodeToString(m.Priv.Public().(ed25519.PublicKey))
}

// Attest implements Backend.
func (m *MockBackend) Attest(_ context.Context, reportData [32]byte, ev *Evidence) error {
	if len(m.Priv) != ed25519.PrivateKeySize {
		return errors.New("mock backend: no signing key")
	}
	ev.Backend = BackendMock
	ev.MockWarning = MockWarningText
	ev.Mock = &MockEvidence{
		PubkeyEd25519: m.PubkeyHex(),
		Signature:     hex.EncodeToString(ed25519.Sign(m.Priv, MockSigningMessage(reportData))),
	}
	return nil
}

// LoadOrCreateMockKey reads a hex ed25519 seed from path, or generates one and
// writes it with mode 0600 (creating the parent directory with mode 0700).
func LoadOrCreateMockKey(path string) (ed25519.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		seed, err := hex.DecodeString(strings.TrimSpace(string(data)))
		if err != nil || len(seed) != ed25519.SeedSize {
			return nil, fmt.Errorf("%s: want a %d-byte hex ed25519 seed", path, ed25519.SeedSize)
		}
		return ed25519.NewKeyFromSeed(seed), nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	if _, err := f.WriteString(hex.EncodeToString(seed) + "\n"); err != nil {
		f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	return ed25519.NewKeyFromSeed(seed), nil
}
