package keyd

import "net/http"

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
