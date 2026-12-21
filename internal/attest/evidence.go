package attest

import (
	"context"
	"encoding/json"
)

// EvidenceVersion is the only evidence format version this package emits and
// accepts.
const EvidenceVersion = 1

// Backend names.
const (
	BackendMock   = "mock"
	BackendDstack = "dstack"
)

// MockWarningText labels every piece of mock evidence. Verifiers refuse mock
// evidence that does not carry it verbatim.
const MockWarningText = "MOCK ATTESTATION - NOT A TEE - PROVIDES NO HARDWARE GUARANTEE"

// Evidence is the JSON body served at GET /attestation.
type Evidence struct {
	Version     int             `json:"version"`
	Backend     string          `json:"backend"`
	MockWarning string          `json:"mock_warning,omitempty"`
	Binding     Binding         `json:"binding"`
	LunarPubkey string          `json:"lunar_pubkey,omitempty"` // hex of keyd's ephemeral X25519 public key
	ReportData  string          `json:"report_data"`            // hex of the 32-byte sha256(JCS(binding))
	Mock        *MockEvidence   `json:"mock,omitempty"`
	Dstack      *DstackEvidence `json:"dstack,omitempty"`
}

// MockEvidence is an ed25519 signature over MockSigningMessage(report_data).
// It proves nothing about hardware; it only lets the whole verification path
// run without a TEE.
type MockEvidence struct {
	PubkeyEd25519 string `json:"pubkey_ed25519"` // hex, informational: verifiers use their pinned key
	Signature     string `json:"signature"`      // hex
}

// DstackEvidence is what the dstack guest agent returned for this request.
// Exactly one of Attestation and Quote is set: Attestation on dstack OS 0.6.0
// or newer, Quote (with EventLog and VMConfig) on 0.5.x, whose guest agent has
// no /v1 API.
type DstackEvidence struct {
	Attestation  string          `json:"attestation,omitempty"` // hex, from POST /v1/Attest
	Quote        string          `json:"quote,omitempty"`       // hex TDX quote, from POST /GetQuote
	VMConfig     string          `json:"vm_config,omitempty"`   // from POST /GetQuote, as dstack-verifier wants it
	ComposeHash  string          `json:"compose_hash,omitempty"`
	AppCompose   string          `json:"app_compose,omitempty"`
	AppID        string          `json:"app_id,omitempty"`
	InstanceID   string          `json:"instance_id,omitempty"`
	EventLog     json.RawMessage `json:"event_log,omitempty"`
	ReportData64 string          `json:"report_data_64"` // hex of the 64-byte zero-padded report_data sent to dstack
}

// Backend produces hardware (or mock) evidence over a report_data value.
// Attest fills in ev.Backend and the backend's own section of ev.
type Backend interface {
	Name() string
	Attest(ctx context.Context, reportData [32]byte, ev *Evidence) error
}
