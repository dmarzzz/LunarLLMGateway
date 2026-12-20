package keyd

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"
)

// Readiness is private. Never send a prompt or forward a caller's headers.
func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	if !s.modelsAvailable(ctx) {
		writeError(w, http.StatusServiceUnavailable, "upstream does not list all enabled models")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) modelsAvailable(ctx context.Context) bool {
	want := s.cfg.enabledModels()
	if len(want) == 0 {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.cfg.UpstreamBase+"/models", nil)
	if err != nil {
		return false
	}
	if s.cfg.UpstreamKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.cfg.UpstreamKey)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var list struct{ Data []modelEntry }
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&list) != nil {
		return false
	}
	available := make(map[string]bool, len(list.Data))
	for _, m := range list.Data {
		available[m.ID] = true
	}
	for _, id := range want {
		if !available[id] {
			return false
		}
	}
	return true
}

type modelEntry struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

// handleModels serves GET /v1/models: the priced, enabled models in the
// OpenAI list shape clientd reads (model_budget.go:215-262).
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.PublicModels() {
		if _, ok := s.inferenceAuth(w, r, "models"); !ok {
			return
		}
	}
	data := make([]modelEntry, 0, len(s.cfg.Prices))
	for _, m := range s.cfg.enabledModels() {
		data = append(data, modelEntry{ID: m, Object: "model", Created: 0, OwnedBy: "keyd"})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// handleModelTickets serves GET /chat/model-tickets: {"<model>": tier}.
func (s *Server) handleModelTickets(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.cfg.modelTickets())
}

// handlePinnedModels serves GET /chat/pinned-models: {"disabled_models":[...]}
// with an array that is never null.
func (s *Server) handlePinnedModels(w http.ResponseWriter, r *http.Request) {
	disabled := make([]string, 0, len(s.cfg.DisabledModels))
	disabled = append(disabled, s.cfg.DisabledModels...)
	writeJSON(w, http.StatusOK, map[string]any{"disabled_models": disabled})
}
