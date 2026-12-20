package keyd

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestKey(t *testing.T, limit float64) (*Key, string) {
	t.Helper()
	plain, hash, err := newKey()
	if err != nil {
		t.Fatal(err)
	}
	exp, _ := parseExpiry(testExpiry)
	return &Key{Hash: hash, Name: "n", Limit: limit, LimitNano: limitNano(limit), ExpiresAtRaw: testExpiry, ExpiresAt: exp, IncludeBYOK: true, CreatedAt: time.Now().UTC()}, plain
}

func TestStorePersistReload(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	logger := NewLogger(io.Discard)
	s, err := OpenStore(dir, logger)
	if err != nil {
		t.Fatal(err)
	}
	k, plain := newTestKey(t, 0.5)
	if err := s.insert(k); err != nil {
		t.Fatal(err)
	}
	k2, _ := newTestKey(t, 1)
	if err := s.insert(k2); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	res, err := s.reserve(k.Hash, 1000, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := settleAt(res, 700); got != 700 {
		t.Fatalf("settled %d", got)
	}
	if _, err := s.reserve(k.Hash, 5000, now); err != nil { // left in flight
		t.Fatal(err)
	}
	if _, err := s.setDisabled(k2.Hash, true); err != nil {
		t.Fatal(err)
	}

	fi, err := os.Stat(filepath.Join(dir, stateFileName))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("state file mode %v, want 0600", fi.Mode().Perm())
	}
	di, _ := os.Stat(dir)
	if di.Mode().Perm() != 0o700 {
		t.Fatalf("state dir mode %v, want 0700", di.Mode().Perm())
	}
	raw, _ := os.ReadFile(filepath.Join(dir, stateFileName))
	if strings.Contains(string(raw), plain) {
		t.Fatal("plaintext key persisted")
	}
	if strings.Contains(string(raw), "reserved") {
		t.Fatal("reservations persisted")
	}
	var st stateFile
	if err := json.Unmarshal(raw, &st); err != nil || st.Version != 1 || len(st.Keys) != 2 {
		t.Fatalf("state file: %v %+v", err, st)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("temp files left behind: %v", entries)
	}

	// Earlier versions kept deleted keys on disk. The next write drops them.
	old, _ := newTestKey(t, 1)
	old.Deleted = true
	st.Keys = append(st.Keys, *old)
	if err := os.WriteFile(filepath.Join(dir, stateFileName), mustJSON(t, st), 0o600); err != nil {
		t.Fatal(err)
	}
	s2, err := OpenStore(dir, logger)
	if err != nil {
		t.Fatal(err)
	}
	if s2.Len() != 2 {
		t.Fatal("legacy tombstone kept in memory")
	}
	usage, reserved, limit, ok := s2.accounting(k.Hash)
	if !ok || usage != 700 || reserved != 0 || limit != limitNano(0.5) {
		t.Fatalf("reloaded accounting %d %d %d %v", usage, reserved, limit, ok)
	}
	got, err := s2.get(k.Hash)
	if err != nil || got.Limit != 0.5 || got.ExpiresAtRaw != testExpiry || !got.ExpiresAt.Equal(k.ExpiresAt) || !got.IncludeBYOK || got.Name != "n" {
		t.Fatalf("reloaded key %+v %v", got, err)
	}
	if h, err := s2.authenticate(plain, time.Now()); err != nil || h != k.Hash {
		t.Fatalf("reloaded key does not authenticate: %v", err)
	}
	if g2, _ := s2.get(k2.Hash); !g2.Disabled {
		t.Fatal("disabled flag lost on reload")
	}
	if err := s2.remove(k2.Hash); err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(filepath.Join(dir, stateFileName))
	if err != nil {
		t.Fatal(err)
	}
	if s2.Len() != 1 || strings.Contains(string(raw), old.Hash) || strings.Contains(string(raw), k2.Hash) {
		t.Fatal("deleted keys retained")
	}
	s3, err := OpenStore(dir, logger)
	if err != nil || s3.Len() != 1 {
		t.Fatalf("reload after delete: %v", err)
	}
	if got, err := s3.get(k.Hash); err != nil || got.UsageNano != 700 {
		t.Fatalf("surviving key: %+v %v", got, err)
	}
}

func TestStoreDeleteFailureKeepsFinalUsageForRetry(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenStore(dir, NewLogger(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	k, plain := newTestKey(t, 1)
	if err := s.insert(k); err != nil {
		t.Fatal(err)
	}
	r, err := s.reserve(k.Hash, 1000, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	r.setCharge(700)
	s.dir = filepath.Join(dir, "missing")
	if err := s.remove(k.Hash); err == nil {
		t.Fatal("deletion succeeded without writing state")
	}
	if _, err := s.authenticate(plain, time.Now()); err != errUnauthorized {
		t.Fatal("failed deletion left key usable")
	}
	if got, err := s.get(k.Hash); err != nil || !got.Disabled || got.UsageNano != 700 || got.ReservedNano != 0 {
		t.Fatalf("failed deletion lost final usage: %+v %v", got, err)
	}
	s.dir = dir
	if err := s.remove(k.Hash); err != nil || s.Len() != 0 {
		t.Fatalf("retry: %v", err)
	}
}

func TestStoreRejectsCorruptState(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, stateFileName), []byte(`{"version":1,"keys":[{"hash":"zz"}]}`), 0o600)
	if _, err := OpenStore(dir, NewLogger(io.Discard)); err == nil {
		t.Fatal("accepted an invalid hash")
	}
	os.WriteFile(filepath.Join(dir, stateFileName), []byte(`{`), 0o600)
	if _, err := OpenStore(dir, NewLogger(io.Discard)); err == nil {
		t.Fatal("accepted truncated state")
	}
}

func TestStoreInsertRollsBackOnPersistFailure(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenStore(dir, NewLogger(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	k, _ := newTestKey(t, 1)
	if err := s.insert(k); err == nil {
		if os.Geteuid() == 0 {
			t.Skip("root ignores directory permissions")
		}
		t.Fatal("insert succeeded in a read-only dir")
	}
	if _, err := s.get(k.Hash); err != errNotFound {
		t.Fatal("unpersisted key kept in memory")
	}
}
