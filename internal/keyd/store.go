package keyd

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

const stateFileName = "keys.json"

var (
	errNotFound     = errors.New("key not found")
	errUnauthorized = errors.New("invalid, disabled or expired key")
	errLimit        = errors.New("key spending limit would be exceeded")
	errKeyRetired   = errors.New("key disabled, deleted or expired during the request")
)

// Key is one issued runtime key. Only the sha256 hash of the plaintext key is
// kept. Limit and ExpiresAtRaw are the values sent at creation, echoed back
// unchanged; LimitNano and ExpiresAt are what enforcement uses.
type Key struct {
	Hash         string    `json:"hash"`
	Name         string    `json:"name"`
	Limit        float64   `json:"limit"`
	LimitNano    int64     `json:"limit_nano"`
	ExpiresAtRaw string    `json:"expires_at"`
	ExpiresAt    time.Time `json:"-"`
	IncludeBYOK  bool      `json:"include_byok_in_limit"`
	UsageNano    int64     `json:"usage_nano"`
	ReservedNano int64     `json:"-"` // in-flight worst cases; never persisted
	Disabled     bool      `json:"disabled"`
	Deleted      bool      `json:"deleted,omitempty"` // legacy tombstone, read only
	CreatedAt    time.Time `json:"created_at"`
}

type stateFile struct {
	Version int   `json:"version"`
	Keys    []Key `json:"keys"`
}

// Store holds all keys in memory behind one mutex and persists them
// atomically to state_dir/keys.json.
type Store struct {
	mu       sync.Mutex
	keys     map[string]*Key
	inflight map[string]map[*reservation]struct{} // unsettled reservations by key hash

	dir       string
	persistMu sync.Mutex // serializes snapshot+write so the newest state lands last
	log       eventLog
}

// OpenStore loads (or initializes) the key state in dir. In-flight
// reservations from a previous process are dropped.
func OpenStore(dir string, logger *slog.Logger) (*Store, error) {
	if dir == "" {
		return nil, errors.New("store: state dir is required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	s := &Store{keys: make(map[string]*Key), inflight: make(map[string]map[*reservation]struct{}), dir: dir, log: eventLog{logger}}
	data, err := os.ReadFile(filepath.Join(dir, stateFileName))
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	var st stateFile
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("store: decode %s: %w", stateFileName, err)
	}
	for _, k := range st.Keys {
		if !validHash(k.Hash) {
			return nil, errors.New("store: state file holds an invalid key hash")
		}
		if k.Deleted {
			continue
		}
		exp, err := parseExpiry(k.ExpiresAtRaw)
		if err != nil {
			return nil, fmt.Errorf("store: key %s: %w", hashPrefix(k.Hash), err)
		}
		k.ExpiresAt = exp
		k.ReservedNano = 0
		s.keys[k.Hash] = &k
	}
	return s, nil
}

// Len includes disabled and expired keys awaiting settlement.
func (s *Store) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.keys)
}

// persist writes a snapshot of every key: temp file, fsync, rename, fsync dir.
func (s *Store) persist() error {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	return s.writeSnapshot()
}

// writeSnapshot requires persistMu.
func (s *Store) writeSnapshot() error {
	data, err := json.Marshal(stateFile{Version: 1, Keys: s.list()})
	if err != nil {
		return err
	}
	return writeFileAtomic(s.dir, stateFileName, data)
}

func writeFileAtomic(dir, name string, data []byte) (err error) {
	f, err := os.CreateTemp(dir, "."+name+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()
	if err = f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err = f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func keyLess(a, b *Key) bool {
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.Before(b.CreatedAt)
	}
	return a.Hash < b.Hash
}

// insert adds a new key and persists it; on a persist failure the key is
// removed again so a key the caller never received cannot be used.
func (s *Store) insert(k *Key) error {
	s.mu.Lock()
	if _, dup := s.keys[k.Hash]; dup {
		s.mu.Unlock()
		return errors.New("store: duplicate key hash")
	}
	s.keys[k.Hash] = k
	s.mu.Unlock()
	if err := s.persist(); err != nil {
		s.mu.Lock()
		delete(s.keys, k.Hash)
		s.mu.Unlock()
		return err
	}
	return nil
}

// get returns a copy of a live (non-deleted) key.
func (s *Store) get(hash string) (Key, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := s.keys[hash]
	if k == nil {
		return Key{}, errNotFound
	}
	return *k, nil
}

// setDisabled updates the disabled flag and persists. Disabling first settles
// and then stops the key's in-flight requests, so the returned usage is final:
// serverd reads it once and bills the lease from it. The in-memory change
// stands even if persisting fails (the caller reports the error).
func (s *Store) setDisabled(hash string, disabled bool) (Key, error) {
	s.mu.Lock()
	k := s.keys[hash]
	if k == nil {
		s.mu.Unlock()
		return Key{}, errNotFound
	}
	k.Disabled = disabled
	stop := func() {}
	if disabled {
		stop = s.retireLocked(hash)
	}
	c := *k
	s.mu.Unlock()
	stop()
	return c, s.persist()
}

// Only DELETE discards usage. A retry must not see "not found" until the
// deletion is durable, since serverd treats that as success.
func (s *Store) remove(hash string) error {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	s.mu.Lock()
	k := s.keys[hash]
	if k == nil {
		s.mu.Unlock()
		return errNotFound
	}
	k.Disabled = true
	stop := s.retireLocked(hash)
	delete(s.keys, hash)
	s.mu.Unlock()
	stop()
	if err := s.writeSnapshot(); err != nil {
		s.mu.Lock()
		s.keys[hash] = k // keep final usage available, with spending stopped
		s.mu.Unlock()
		return err
	}
	return nil
}

// list returns copies of the live keys sorted by (created_at, hash).
func (s *Store) list() []Key {
	s.mu.Lock()
	out := make([]Key, 0, len(s.keys))
	for _, k := range s.keys {
		out = append(out, *k)
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return keyLess(&out[i], &out[j]) })
	return out
}

// accounting returns usage, reservations and the limit, all in nano-USD.
func (s *Store) accounting(hash string) (usage, reserved, limit int64, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := s.keys[hash]
	if k == nil {
		return 0, 0, 0, false
	}
	return k.UsageNano, k.ReservedNano, k.LimitNano, true
}
