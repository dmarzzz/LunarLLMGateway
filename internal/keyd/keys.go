package keyd

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"strings"
	"time"
)

// keyPrefix marks keys issued by keyd.
const keyPrefix = "sk-keyd-"

// newKey returns a fresh plaintext key (32 random bytes, hex) and its id, the
// sha256 hex of the full plaintext key (the same id OpenRouter uses).
func newKey() (plain, hash string, err error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", "", err
	}
	plain = keyPrefix + hex.EncodeToString(b[:])
	return plain, hashKey(plain), nil
}

func hashKey(plain string) string {
	sum := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(sum[:])
}

// validHash reports whether h is a lowercase sha256 hex id.
func validHash(h string) bool {
	if len(h) != 64 {
		return false
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// parseExpiry parses an RFC 3339 timestamp with or without fractional seconds.
func parseExpiry(raw string) (time.Time, error) {
	return time.Parse(time.RFC3339Nano, raw)
}

// bearerToken extracts the token of an "Authorization: Bearer <token>" header.
func bearerToken(r *http.Request) (string, bool) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	tok = strings.TrimSpace(tok)
	return tok, ok && tok != ""
}

// usable reports whether a key may be spent at now.
func (k *Key) usable(now time.Time) bool {
	return !k.Deleted && !k.Disabled && now.Before(k.ExpiresAt)
}

// authenticate maps a plaintext key to its hash, rejecting unknown, deleted,
// disabled and expired keys.
func (s *Store) authenticate(plain string, now time.Time) (string, error) {
	if plain == "" {
		return "", errUnauthorized
	}
	h := hashKey(plain)
	s.mu.Lock()
	defer s.mu.Unlock()
	k := s.keys[h]
	if k == nil || subtle.ConstantTimeCompare([]byte(k.Hash), []byte(h)) != 1 || !k.usable(now) {
		return "", errUnauthorized
	}
	return h, nil
}
