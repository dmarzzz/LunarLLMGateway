package attest

import (
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
)

// NewHandler serves GET /attestation?nonce=<hex>. tmpl carries the manifest
// hash and the endpoint key; the nonce is filled in per request.
func NewHandler(tmpl Binding, backend Backend) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/attestation", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			httpError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		nonce := r.URL.Query().Get("nonce")
		if err := ValidateNonce(nonce); err != nil {
			httpError(w, http.StatusBadRequest, err.Error())
			return
		}
		b := tmpl
		b.Nonce = nonce
		if err := b.Validate(); err != nil {
			log.Printf("attest: invalid binding: %v", err)
			httpError(w, http.StatusInternalServerError, "invalid server binding")
			return
		}
		rd := ReportData(b)
		ev := &Evidence{
			Version:    EvidenceVersion,
			Binding:    b,
			ReportData: hex.EncodeToString(rd[:]),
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

func httpError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
