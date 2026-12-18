package keyd

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
)

const (
	maxChatBody     = 1 << 20
	maxUpstreamBody = 16 << 20
)

// chatUsage is the OpenAI usage object; only token counts are read.
type chatUsage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
}

// chatRequest is a validated, rewritten chat request.
type chatRequest struct {
	model     string
	stream    bool
	capTokens int64
	asked     int64  // the client's largest max_tokens / max_completion_tokens (0: none)
	body      []byte // rewritten body forwarded upstream
}

// requestError is a client error with an HTTP status and a fixed message.
type requestError struct {
	status int
	msg    string
}

func (e *requestError) Error() string { return e.msg }

// parseChatRequest validates the body and rewrites it: max_tokens becomes the
// enforced cap, max_completion_tokens is dropped, and streams request a final
// usage chunk. Error messages never quote the body.
func (s *Server) parseChatRequest(raw []byte) (*chatRequest, error) {
	var req map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&req); err != nil || req == nil {
		return nil, &requestError{http.StatusBadRequest, "request body must be a JSON object"}
	}
	model, _ := req["model"].(string)
	if _, ok := s.rates[model]; !ok || s.disabled[model] {
		return nil, &requestError{http.StatusBadRequest, "model is not available"}
	}
	if n, ok := req["n"]; ok {
		if v, err := positiveInt(n); err != nil || v != 1 {
			return nil, &requestError{http.StatusBadRequest, "n must be 1"}
		}
	}
	var requested []int64
	for _, field := range []string{"max_tokens", "max_completion_tokens"} {
		v, ok := req[field]
		if !ok || v == nil {
			continue
		}
		n, err := positiveInt(v)
		if err != nil {
			return nil, &requestError{http.StatusBadRequest, field + " must be a positive integer"}
		}
		requested = append(requested, n)
	}
	cr := &chatRequest{model: model, capTokens: capTokens(requested, s.cfg.DefaultMaxTokens)}
	for _, n := range requested {
		cr.asked = max(cr.asked, n)
	}
	switch v := req["stream"].(type) {
	case nil:
	case bool:
		cr.stream = v
	default:
		return nil, &requestError{http.StatusBadRequest, "stream must be a boolean"}
	}
	req["max_tokens"] = cr.capTokens
	delete(req, "max_completion_tokens")
	if cr.stream {
		opts, _ := req["stream_options"].(map[string]any)
		if opts == nil {
			opts = map[string]any{}
		}
		opts["include_usage"] = true
		req["stream_options"] = opts
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, &requestError{http.StatusBadRequest, "request body must be a JSON object"}
	}
	cr.body = body
	return cr, nil
}

func positiveInt(v any) (int64, error) {
	num, ok := v.(json.Number)
	if !ok {
		return 0, errors.New("not a number")
	}
	if n, err := num.Int64(); err == nil {
		if n <= 0 {
			return 0, errors.New("not positive")
		}
		return n, nil
	}
	f, err := num.Float64()
	if err != nil || f <= 0 || f != math.Trunc(f) {
		return 0, errors.New("not a positive integer")
	}
	if f > math.MaxInt64/2 {
		return math.MaxInt64 / 2, nil
	}
	return int64(f), nil
}

// handleChat serves POST /v1/chat/completions: authenticate, reserve the
// worst case, forward, settle the actual cost.
func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	const route = "chat"
	hash, ok := s.inferenceAuth(w, r, route)
	if !ok {
		return
	}
	prefix := hashPrefix(hash)
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxChatBody))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			s.reject(w, route, prefix, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		s.reject(w, route, prefix, http.StatusBadRequest, "request body unreadable")
		return
	}
	cr, err := s.parseChatRequest(raw)
	if err != nil {
		var re *requestError
		errors.As(err, &re)
		s.reject(w, route, prefix, re.status, re.msg)
		return
	}
	rt := s.rates[cr.model]
	worst := rt.worstCase(len(raw), cr.capTokens)
	// As OpenRouter does, a max_tokens the key's remaining limit cannot
	// cover is refused (402), not silently truncated: default_max_tokens only
	// bounds what is forwarded and reserved.
	need := rt.worstCase(len(raw), cr.asked)
	switch err := s.store.reserveCovering(hash, worst, need, s.now()); {
	case errors.Is(err, errLimit):
		s.reject(w, route, prefix, http.StatusPaymentRequired, "key spending limit would be exceeded; lower max_tokens or use a key with more remaining limit")
		return
	case err != nil:
		s.reject(w, route, prefix, http.StatusUnauthorized, "invalid, disabled or expired key")
		return
	}

	// Settlement: charge the worst case unless the outcome proves otherwise.
	st := &settlement{charge: worst, status: http.StatusOK, outcome: "ok"}
	defer func() {
		charged := s.store.settle(hash, worst, st.charge)
		s.log.request(route, prefix, cr.model, st.status, len(raw), st.respBytes, charged, st.outcome)
	}()

	up, err := http.NewRequestWithContext(r.Context(), http.MethodPost, s.upstreamURL, bytes.NewReader(cr.body))
	if err != nil {
		st.charge, st.status, st.outcome = 0, http.StatusInternalServerError, "request_build_failed"
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	up.Header.Set("Content-Type", "application/json")
	if cr.stream {
		up.Header.Set("Accept", "text/event-stream")
	} else {
		up.Header.Set("Accept", "application/json")
	}
	if s.cfg.UpstreamKey != "" {
		up.Header.Set("Authorization", "Bearer "+s.cfg.UpstreamKey)
	}
	resp, err := s.client.Do(up)
	if err != nil {
		if r.Context().Err() != nil {
			// The client left while the upstream may already be working.
			st.status, st.outcome = 499, "client_gone"
			return
		}
		st.charge, st.status, st.outcome = 0, http.StatusBadGateway, "upstream_unavailable"
		writeError(w, http.StatusBadGateway, "upstream unavailable")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		s.forwardUpstreamError(w, resp, st)
		return
	}
	if cr.stream {
		s.relayStream(w, r, resp, rt, worst, st)
	} else {
		s.relayJSON(w, r, resp, rt, worst, st)
	}
}

// settlement accumulates what handleChat logs and charges.
type settlement struct {
	charge    int64
	status    int
	respBytes int
	outcome   string
}

// forwardUpstreamError relays an upstream 4xx (status and body) or maps a
// 5xx to a generic 502. Nothing is charged: the upstream refused the work.
func (s *Server) forwardUpstreamError(w http.ResponseWriter, resp *http.Response, st *settlement) {
	st.charge, st.outcome = 0, "upstream_error"
	st.status = resp.StatusCode
	if resp.StatusCode >= 500 || resp.StatusCode < 400 {
		n, _ := io.Copy(io.Discard, io.LimitReader(resp.Body, maxUpstreamBody))
		st.respBytes = int(n)
		writeError(w, http.StatusBadGateway, fmt.Sprintf("upstream returned status %d", resp.StatusCode))
		return
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamBody))
	st.respBytes = len(body)
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json"
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

// relayJSON forwards a non-streaming completion with usage.cost (USD) set to
// the charged amount.
func (s *Server) relayJSON(w http.ResponseWriter, r *http.Request, resp *http.Response, rt rate, worst int64, st *settlement) {
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamBody+1))
	st.respBytes = len(data)
	if err != nil || len(data) > maxUpstreamBody {
		if r.Context().Err() != nil {
			st.status, st.outcome = 499, "client_gone"
			return
		}
		st.status, st.outcome = http.StatusBadGateway, "upstream_read_failed"
		writeError(w, http.StatusBadGateway, "upstream response failed")
		return
	}
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if dec.Decode(&doc) == nil && doc != nil {
		if u := usageFromDoc(doc); u != nil {
			st.charge = min(rt.cost(u.PromptTokens, u.CompletionTokens), worst)
			um := doc["usage"].(map[string]any)
			um["cost"] = usd(st.charge)
			if out, err := json.Marshal(doc); err == nil {
				data = out
			}
		} else {
			st.outcome = "no_usage"
		}
	} else {
		st.outcome = "no_usage"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	st.status = resp.StatusCode
	if _, err := w.Write(data); err != nil && st.outcome == "ok" {
		st.outcome = "client_gone_after_usage"
	}
}

func usageFromDoc(doc map[string]any) *chatUsage {
	um, ok := doc["usage"].(map[string]any)
	if !ok {
		return nil
	}
	p, perr := tokenCount(um["prompt_tokens"])
	c, cerr := tokenCount(um["completion_tokens"])
	if perr != nil || cerr != nil {
		return nil
	}
	return &chatUsage{PromptTokens: p, CompletionTokens: c}
}

func tokenCount(v any) (int64, error) {
	num, ok := v.(json.Number)
	if !ok {
		return 0, errors.New("missing")
	}
	n, err := num.Int64()
	if err != nil || n < 0 {
		return 0, errors.New("invalid")
	}
	return n, nil
}

// relayStream passes SSE lines through as they arrive, flushing each, and
// watches data lines for the final usage chunk.
func (s *Server) relayStream(w http.ResponseWriter, r *http.Request, resp *http.Response, rt rate, worst int64, st *settlement) {
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "text/event-stream"
	}
	h := w.Header()
	h.Set("Content-Type", ct)
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(resp.StatusCode)
	st.status = resp.StatusCode
	rc := http.NewResponseController(w)
	_ = rc.Flush()

	var usage *chatUsage
	br := bufio.NewReaderSize(resp.Body, 32<<10)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			st.respBytes += len(line)
			if u := sseUsage(line); u != nil {
				usage = u
			}
			if _, werr := w.Write(line); werr != nil {
				st.outcome = "client_gone"
				break
			}
			if ferr := rc.Flush(); ferr != nil {
				st.outcome = "client_gone"
				break
			}
		}
		if err != nil {
			if err != io.EOF {
				if r.Context().Err() != nil {
					st.outcome = "client_gone"
				} else {
					st.outcome = "upstream_stream_failed"
				}
			}
			break
		}
	}
	if usage != nil {
		st.charge = min(rt.cost(usage.PromptTokens, usage.CompletionTokens), worst)
	} else if st.outcome == "ok" {
		st.outcome = "no_usage"
	}
}

// sseUsage returns the usage carried by an SSE "data: {...}" line, if any.
func sseUsage(line []byte) *chatUsage {
	line = bytes.TrimRight(line, "\r\n")
	payload, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok {
		return nil
	}
	payload = bytes.TrimLeft(payload, " ")
	if len(payload) == 0 || payload[0] != '{' {
		return nil
	}
	var chunk struct {
		Usage *struct {
			PromptTokens     *int64 `json:"prompt_tokens"`
			CompletionTokens *int64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(payload, &chunk) != nil || chunk.Usage == nil {
		return nil
	}
	u := chunk.Usage
	if u.PromptTokens == nil || u.CompletionTokens == nil || *u.PromptTokens < 0 || *u.CompletionTokens < 0 {
		return nil
	}
	return &chatUsage{PromptTokens: *u.PromptTokens, CompletionTokens: *u.CompletionTokens}
}
