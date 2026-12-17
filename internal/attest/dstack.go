package attest

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// DefaultDstackSock is where Phala's dstack guest agent listens inside a CVM.
const DefaultDstackSock = "/var/run/dstack.sock"

// dstackBase is the URL authority used over the unix socket (ignored by the
// dialer, but it is what the dstack docs use).
const dstackBase = "http://dstack"

// maxDstackBody bounds responses read from the guest agent.
const maxDstackBody = 16 << 20

// DstackBackend asks the dstack guest agent for an attestation over
// report_data. See https://github.com/Dstack-TEE/dstack/blob/master/sdk/curl/api.md.
type DstackBackend struct {
	SockPath       string       // default DefaultDstackSock
	AppComposePath string       // optional: read app_compose from this file instead of /v1/Info
	Client         *http.Client // optional: overrides the unix-socket client

	once   sync.Once
	client *http.Client
}

// Name implements Backend.
func (d *DstackBackend) Name() string { return BackendDstack }

func (d *DstackBackend) httpClient() *http.Client {
	d.once.Do(func() {
		if d.Client != nil {
			d.client = d.Client
			return
		}
		sock := d.SockPath
		if sock == "" {
			sock = DefaultDstackSock
		}
		var dialer net.Dialer
		d.client = &http.Client{
			Timeout: 30 * time.Second,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return dialer.DialContext(ctx, "unix", sock)
				},
			},
		}
	})
	return d.client
}

type dstackAttestResponse struct {
	Attestation string `json:"attestation"`
}

type dstackInfo struct {
	AppID       string          `json:"app_id"`
	InstanceID  string          `json:"instance_id"`
	ComposeHash string          `json:"compose_hash"`
	AppCompose  string          `json:"app_compose"`
	TCBInfo     json.RawMessage `json:"tcb_info"`
}

type dstackTCBInfo struct {
	ComposeHash string          `json:"compose_hash"`
	AppCompose  string          `json:"app_compose"`
	EventLog    json.RawMessage `json:"event_log"`
}

// Attest implements Backend.
func (d *DstackBackend) Attest(ctx context.Context, reportData [32]byte, ev *Evidence) error {
	padded := Pad64(reportData)
	rd64 := hex.EncodeToString(padded[:])

	var att dstackAttestResponse
	if err := d.call(ctx, http.MethodPost, "/v1/Attest", map[string]string{"report_data": rd64}, &att); err != nil {
		return err
	}
	if att.Attestation == "" {
		return errors.New("dstack: /v1/Attest returned an empty attestation")
	}

	var info dstackInfo
	if err := d.call(ctx, http.MethodGet, "/v1/Info", nil, &info); err != nil {
		return err
	}
	tcb, err := parseTCBInfo(info.TCBInfo)
	if err != nil {
		return err
	}
	out := &DstackEvidence{
		Attestation:  att.Attestation,
		ComposeHash:  firstNonEmpty(info.ComposeHash, tcb.ComposeHash),
		AppCompose:   firstNonEmpty(info.AppCompose, tcb.AppCompose),
		AppID:        info.AppID,
		InstanceID:   info.InstanceID,
		EventLog:     tcb.EventLog,
		ReportData64: rd64,
	}
	if d.AppComposePath != "" {
		data, err := os.ReadFile(d.AppComposePath)
		if err != nil {
			return fmt.Errorf("dstack: app compose: %w", err)
		}
		out.AppCompose = string(data)
	}
	ev.Backend = BackendDstack
	ev.MockWarning = ""
	ev.Dstack = out
	return nil
}

// parseTCBInfo accepts tcb_info as a JSON object or as a string holding one.
func parseTCBInfo(raw json.RawMessage) (dstackTCBInfo, error) {
	var tcb dstackTCBInfo
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return tcb, nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return tcb, fmt.Errorf("dstack: tcb_info: %w", err)
		}
		if strings.TrimSpace(s) == "" {
			return tcb, nil
		}
		raw = json.RawMessage(s)
	}
	if err := json.Unmarshal(raw, &tcb); err != nil {
		return tcb, fmt.Errorf("dstack: tcb_info: %w", err)
	}
	return tcb, nil
}

func (d *DstackBackend) call(ctx context.Context, method, path string, body any, out any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, dstackBase+path, rdr)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("dstack: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDstackBody))
	if err != nil {
		return fmt.Errorf("dstack: %s %s: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("dstack: %s %s: HTTP %d: %s", method, path, resp.StatusCode, truncate(string(data), 200))
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("dstack: %s %s: decode: %w", method, path, err)
	}
	return nil
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
