package keyd

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"
)

const (
	maxMgmtBody  = 64 << 10
	maxNameBytes = 1024
	listPageSize = 100
	// maxLimitUSD keeps limit*1e9 inside int64.
	maxLimitUSD = 1e9
)

// Server is keyd's HTTP service.
type Server struct {
	boxes       *chatBoxes
	cfg         *Config
	store       *Store
	log         eventLog
	now         func() time.Time
	client      *http.Client
	upstreamURL string
	rates       map[string]rate
	disabled    map[string]bool
	mgmtKeySum  [32]byte
}

// NewServer builds a Server over a resolved config and an open store. Logs
// go to logger.
func NewServer(cfg *Config, store *Store, logger *slog.Logger) *Server {
	s := &Server{
		boxes:       newChatBoxes(),
		cfg:         cfg,
		store:       store,
		log:         eventLog{logger},
		now:         time.Now,
		upstreamURL: cfg.UpstreamBase + "/chat/completions",
		rates:       make(map[string]rate, len(cfg.Prices)),
		disabled:    cfg.disabledSet(),
		mgmtKeySum:  sha256.Sum256([]byte(cfg.ManagementKey)),
	}
	for m, p := range cfg.Prices {
		s.rates[m] = newRate(p)
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 64
	// No overall timeout: streams may run for minutes. Requests carry a
	// context that ends when the client leaves or the key is retired.
	s.client = &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return s
}

// Handler returns keyd's routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/lunar-key", s.boxes.publicKey)
	mux.HandleFunc("POST /v1/keys", s.mgmt("create", s.handleCreate))
	mux.HandleFunc("GET /v1/keys", s.mgmt("list", s.handleList))
	mux.HandleFunc("GET /v1/keys/{hash}", s.mgmt("get", s.handleGet))
	mux.HandleFunc("PATCH /v1/keys/{hash}", s.mgmt("patch", s.handlePatch))
	mux.HandleFunc("DELETE /v1/keys/{hash}", s.mgmt("delete", s.handleDelete))
	mux.HandleFunc("POST /v1/chat/completions", s.handleChat)
	mux.HandleFunc("GET /v1/models", s.handleModels)
	mux.HandleFunc("GET /chat/model-tickets", s.handleModelTickets)
	mux.HandleFunc("GET /chat/pinned-models", s.handlePinnedModels)
	mux.HandleFunc("GET /readyz", s.handleReady)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	return mux
}

// NewHTTPServer wraps the handler with keyd's server timeouts. There is no
// WriteTimeout: streamed completions may legitimately run long.
func (s *Server) NewHTTPServer() *http.Server {
	return &http.Server{
		Addr:              s.cfg.Listen,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

// LogStartup records the serving configuration.
func (s *Server) LogStartup() {
	s.log.startup(s.cfg.Listen, s.cfg.StateDir, s.cfg.UpstreamBase, len(s.rates), s.store.Len())
}

// LogLifecycle records a fixed lifecycle message.
func (s *Server) LogLifecycle(msg string) { s.log.lifecycle(msg) }

type apiError struct {
	Message string `json:"message"`
	Code    int    `json:"code"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]apiError{"error": {Message: msg, Code: status}})
}

func (s *Server) reject(w http.ResponseWriter, route, prefix string, status int, msg string) {
	s.log.rejected(route, prefix, status, msg)
	writeError(w, status, msg)
}

// mgmt requires "Authorization: Bearer <management key>", compared in
// constant time over sha256 digests so length does not leak either.
func (s *Server) mgmt(op string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, ok := bearerToken(r)
		sum := sha256.Sum256([]byte(tok))
		if !ok || subtle.ConstantTimeCompare(sum[:], s.mgmtKeySum[:]) != 1 {
			s.log.mgmt(op, "", http.StatusUnauthorized)
			writeError(w, http.StatusUnauthorized, "management authentication required")
			return
		}
		h(w, r)
	}
}

// inferenceAuth authenticates an issued key; on failure it writes 401.
func (s *Server) inferenceAuth(w http.ResponseWriter, r *http.Request, route string) (string, bool) {
	tok, _ := bearerToken(r)
	hash, err := s.store.authenticate(tok, s.now())
	if err != nil {
		s.reject(w, route, "", http.StatusUnauthorized, "invalid, disabled or expired key")
		return "", false
	}
	return hash, true
}

// keyData is the OpenRouter key object keyd returns.
type keyData struct {
	Hash        string  `json:"hash"`
	Name        string  `json:"name"`
	Limit       float64 `json:"limit"`
	ExpiresAt   string  `json:"expires_at"`
	IncludeBYOK bool    `json:"include_byok_in_limit"`
	Usage       float64 `json:"usage"`
	BYOKUsage   float64 `json:"byok_usage"`
	Disabled    bool    `json:"disabled"`
	CreatedAt   string  `json:"created_at"`
}

func viewKey(k Key) keyData {
	return keyData{
		Hash:        k.Hash,
		Name:        k.Name,
		Limit:       k.Limit,
		ExpiresAt:   k.ExpiresAtRaw,
		IncludeBYOK: k.IncludeBYOK,
		Usage:       usd(k.UsageNano),
		BYOKUsage:   0,
		Disabled:    k.Disabled,
		CreatedAt:   k.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxMgmtBody))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return false
	}
	if err := json.Unmarshal(data, v); err != nil {
		writeError(w, http.StatusBadRequest, "request body must be a JSON object")
		return false
	}
	return true
}

func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name        *string  `json:"name"`
		Limit       *float64 `json:"limit"`
		ExpiresAt   *string  `json:"expires_at"`
		IncludeBYOK *bool    `json:"include_byok_in_limit"`
	}
	if !decodeBody(w, r, &req) {
		s.log.mgmt("create", "", http.StatusBadRequest)
		return
	}
	bad := func(msg string) {
		s.log.mgmt("create", "", http.StatusBadRequest)
		writeError(w, http.StatusBadRequest, msg)
	}
	switch {
	case req.Name == nil || *req.Name == "" || len(*req.Name) > maxNameBytes:
		bad("name is required")
		return
	case req.Limit == nil || math.IsNaN(*req.Limit) || math.IsInf(*req.Limit, 0) || *req.Limit <= 0 || *req.Limit > maxLimitUSD:
		bad("limit must be a finite number of USD greater than 0")
		return
	case req.ExpiresAt == nil:
		bad("expires_at is required")
		return
	}
	now := s.now()
	exp, err := parseExpiry(*req.ExpiresAt)
	if err != nil {
		bad("expires_at must be an RFC 3339 timestamp")
		return
	}
	if !exp.After(now) {
		bad("expires_at must be in the future")
		return
	}
	plain, hash, err := newKey()
	if err != nil {
		s.log.mgmt("create", "", http.StatusInternalServerError)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	k := &Key{
		Hash:         hash,
		Name:         *req.Name,
		Limit:        *req.Limit,
		LimitNano:    limitNano(*req.Limit),
		ExpiresAtRaw: *req.ExpiresAt,
		ExpiresAt:    exp,
		IncludeBYOK:  req.IncludeBYOK != nil && *req.IncludeBYOK,
		CreatedAt:    now.UTC(),
	}
	if err := s.store.insert(k); err != nil {
		s.log.persistFailed(err)
		s.log.mgmt("create", hashPrefix(hash), http.StatusInternalServerError)
		writeError(w, http.StatusInternalServerError, "could not persist key")
		return
	}
	s.log.mgmt("create", hashPrefix(hash), http.StatusCreated)
	writeJSON(w, http.StatusCreated, map[string]any{"key": plain, "data": viewKey(*k)})
}

// pathHash returns the {hash} path value, writing 404 when it is malformed.
func (s *Server) pathHash(w http.ResponseWriter, r *http.Request, op string) (string, bool) {
	h := r.PathValue("hash")
	if !validHash(h) {
		s.log.mgmt(op, "", http.StatusNotFound)
		writeError(w, http.StatusNotFound, "key not found")
		return "", false
	}
	return h, true
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	h, ok := s.pathHash(w, r, "get")
	if !ok {
		return
	}
	k, err := s.store.get(h)
	if err != nil {
		s.log.mgmt("get", hashPrefix(h), http.StatusNotFound)
		writeError(w, http.StatusNotFound, "key not found")
		return
	}
	s.log.mgmt("get", hashPrefix(h), http.StatusOK)
	writeJSON(w, http.StatusOK, map[string]any{"data": viewKey(k)})
}

func (s *Server) handlePatch(w http.ResponseWriter, r *http.Request) {
	h, ok := s.pathHash(w, r, "patch")
	if !ok {
		return
	}
	var req struct {
		Disabled *bool `json:"disabled"`
	}
	if !decodeBody(w, r, &req) {
		s.log.mgmt("patch", hashPrefix(h), http.StatusBadRequest)
		return
	}
	var (
		k   Key
		err error
	)
	if req.Disabled != nil {
		k, err = s.store.setDisabled(h, *req.Disabled)
	} else {
		k, err = s.store.get(h)
	}
	switch {
	case errors.Is(err, errNotFound):
		s.log.mgmt("patch", hashPrefix(h), http.StatusNotFound)
		writeError(w, http.StatusNotFound, "key not found")
		return
	case err != nil:
		s.log.persistFailed(err)
		s.log.mgmt("patch", hashPrefix(h), http.StatusInternalServerError)
		writeError(w, http.StatusInternalServerError, "could not persist key")
		return
	}
	s.log.mgmt("patch", hashPrefix(h), http.StatusOK)
	writeJSON(w, http.StatusOK, map[string]any{"data": viewKey(k)})
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	h, ok := s.pathHash(w, r, "delete")
	if !ok {
		return
	}
	switch err := s.store.remove(h); {
	case errors.Is(err, errNotFound):
		s.log.mgmt("delete", hashPrefix(h), http.StatusNotFound)
		writeError(w, http.StatusNotFound, "key not found")
		return
	case err != nil:
		s.log.persistFailed(err)
		s.log.mgmt("delete", hashPrefix(h), http.StatusInternalServerError)
		writeError(w, http.StatusInternalServerError, "could not persist key")
		return
	}
	s.log.mgmt("delete", hashPrefix(h), http.StatusOK)
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	offset := 0
	if v := r.URL.Query().Get("offset"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			s.log.mgmt("list", "", http.StatusBadRequest)
			writeError(w, http.StatusBadRequest, "offset must be a non-negative integer")
			return
		}
		offset = n
	}
	keys := s.store.list()
	data := make([]keyData, 0, listPageSize)
	if offset < len(keys) {
		end := min(offset+listPageSize, len(keys))
		for _, k := range keys[offset:end] {
			data = append(data, viewKey(k))
		}
	}
	s.log.mgmt("list", "", http.StatusOK)
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}
