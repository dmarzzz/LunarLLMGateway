package attest

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)

// NewHandler serves GET /attestation?nonce=<hex>. tmpl carries the manifest
// hash and the endpoint key; the nonce is filled in per request.
func NewHandler(tmpl Binding, backend Backend) http.Handler {
	return NewHandlerWithLunarKey(tmpl, backend, "")
}

// NewHandlerWithLunarKey reads keyd's current public key on each lunar_key=1
// challenge. Legacy requests keep their original binding and never call keyd.
func NewHandlerWithLunarKey(tmpl Binding, backend Backend, keyURL string) http.Handler {
	client := &http.Client{
		Timeout:       3 * time.Second,
		Transport:     &http.Transport{}, // never route the internal key lookup through an environment proxy
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/attestation", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			httpError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		query := r.URL.Query()
		nonce := query.Get("nonce")
		if err := ValidateNonce(nonce); err != nil {
			httpError(w, http.StatusBadRequest, err.Error())
			return
		}
		b := tmpl
		b.Nonce = nonce
		var pub string
		if values, requested := query["lunar_key"]; requested {
			if len(values) != 1 || values[0] != "1" {
				httpError(w, http.StatusBadRequest, "expected lunar_key=1")
				return
			}
			if keyURL == "" {
				httpError(w, http.StatusServiceUnavailable, "receiver key not configured")
				return
			}
			var err error
			pub, b.LunarPubkeySHA256, err = fetchLunarKey(r.Context(), client, keyURL)
			if err != nil {
				log.Printf("attest: keyd: %v", err)
				httpError(w, http.StatusBadGateway, "receiver key unavailable")
				return
			}
		}
		if err := b.Validate(); err != nil {
			log.Printf("attest: invalid binding: %v", err)
			httpError(w, http.StatusInternalServerError, "invalid server binding")
			return
		}
		rd := ReportData(b)
		ev := &Evidence{
			Version:     EvidenceVersion,
			Binding:     b,
			LunarPubkey: pub,
			ReportData:  hex.EncodeToString(rd[:]),
		}
		if err := backend.Attest(r.Context(), rd, ev); err != nil {
			log.Printf("attest: backend %s: %v", backend.Name(), err)
			httpError(w, http.StatusBadGateway, "attestation backend failed")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if err := enc.Encode(ev); err != nil {
			log.Printf("attest: write: %v", err)
		}
	})
	return mux
}

func fetchLunarKey(ctx context.Context, client *http.Client, keyURL string) (string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, keyURL, nil)
	if err != nil {
		return "", "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	// 64 hex digits, an optional LF and one extra byte to detect oversized responses.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 66))
	if err != nil {
		return "", "", err
	}
	pub := strings.TrimSuffix(string(body), "\n")
	digest, err := lunarPubkeySHA256(pub)
	return pub, digest, err
}

func httpError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
