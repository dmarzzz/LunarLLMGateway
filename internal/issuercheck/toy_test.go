package issuercheck

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	toyMgmtKey = "toy-management-key"
	toyModel   = "toy-model"
	toyInput   = 1.0 // USD per million tokens
	toyOutput  = 2.0
)

// toy is an issuer that answers the five management calls correctly and
// meters the way a plain usage log does: it compares recorded spend with the
// limit when a request arrives and records the request's cost only after it
// has answered. Each fault field breaks one thing serverd checks.
type toy struct {
	latency time.Duration // time the model takes to answer

	faultOpenMgmt      bool // management calls need no key
	faultRoundLimit    bool // echo the limit rounded to cents
	faultMoveExpiry    bool // echo an expiry one second later
	faultNoBYOK        bool // do not echo include_byok_in_limit
	faultNoBYOKUsage   bool // leave byok_usage out of the key object
	faultDisableEcho   bool // answer a disable with disabled false
	faultIgnoreOffset  bool // return the first page for every offset
	faultSilentDelete  bool // answer a delete with 200 and an empty object
	faultDeleteMissing bool // answer 500 for a key that is gone
	faultNullName      bool // list a key of another system with "name": null

	mu    sync.Mutex
	keys  map[string]*toyKey
	order []string
}

type toyKey struct {
	plain    string
	name     string
	limit    float64
	expires  time.Time
	echo     string
	byok     bool
	usage    float64
	disabled bool
	nameless bool // listed with "name": null
}

func newToy(t *testing.T, mutate func(*toy)) *httptest.Server {
	y := &toy{latency: 800 * time.Millisecond, keys: map[string]*toyKey{}}
	if mutate != nil {
		mutate(y)
	}
	if y.faultNullName {
		y.keys["another-system"] = &toyKey{nameless: true, limit: 1, echo: "2030-01-01T00:00:00.000Z"}
		y.order = append(y.order, "another-system")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/keys", y.mgmt(y.create))
	mux.HandleFunc("GET /v1/keys", y.mgmt(y.list))
	mux.HandleFunc("GET /v1/keys/{hash}", y.mgmt(y.get))
	mux.HandleFunc("PATCH /v1/keys/{hash}", y.mgmt(y.patch))
	mux.HandleFunc("DELETE /v1/keys/{hash}", y.mgmt(y.remove))
	mux.HandleFunc("POST /v1/chat/completions", y.chat)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (y *toy) mgmt(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !y.faultOpenMgmt && r.Header.Get("Authorization") != "Bearer "+toyMgmtKey {
			reply(w, http.StatusUnauthorized, map[string]string{"error": "management key required"})
			return
		}
		h(w, r)
	}
}

// view requires y.mu.
func (y *toy) view(hash string, k *toyKey) map[string]any {
	v := map[string]any{
		"hash": hash, "name": k.name, "limit": k.limit, "expires_at": k.echo,
		"include_byok_in_limit": k.byok, "usage": k.usage, "byok_usage": 0, "disabled": k.disabled,
	}
	if y.faultNoBYOKUsage {
		delete(v, "byok_usage")
	}
	if k.nameless {
		v["name"] = nil
	}
	return v
}

func (y *toy) create(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name      string  `json:"name"`
		Limit     float64 `json:"limit"`
		ExpiresAt string  `json:"expires_at"`
		BYOK      bool    `json:"include_byok_in_limit"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	exp, err := time.Parse(time.RFC3339, req.ExpiresAt)
	if err != nil || req.Name == "" || req.Limit <= 0 {
		reply(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
		return
	}
	var b [24]byte
	_, _ = rand.Read(b[:])
	plain, hash := "sk-toy-"+hex.EncodeToString(b[:16]), hex.EncodeToString(b[16:])
	// Like OpenRouter, echo whole seconds with a .000Z suffix.
	k := &toyKey{plain: plain, name: req.Name, limit: req.Limit, expires: exp, byok: req.BYOK,
		echo: exp.UTC().Format("2006-01-02T15:04:05.000Z")}
	if y.faultRoundLimit {
		k.limit = float64(int64(req.Limit*100)) / 100
	}
	if y.faultMoveExpiry {
		k.echo = exp.Add(time.Second).UTC().Format("2006-01-02T15:04:05.000Z")
	}
	if y.faultNoBYOK {
		k.byok = false
	}
	y.mu.Lock()
	y.keys[hash] = k
	y.order = append(y.order, hash)
	v := y.view(hash, k)
	y.mu.Unlock()
	reply(w, http.StatusCreated, map[string]any{"key": plain, "data": v})
}

func (y *toy) list(w http.ResponseWriter, r *http.Request) {
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if y.faultIgnoreOffset {
		offset = 0
	}
	y.mu.Lock()
	defer y.mu.Unlock()
	data := []any{}
	for i := offset; i < len(y.order) && len(data) < 2; i++ { // pages of two
		data = append(data, y.view(y.order[i], y.keys[y.order[i]]))
	}
	reply(w, http.StatusOK, map[string]any{"data": data})
}

func (y *toy) missing(w http.ResponseWriter) {
	if y.faultDeleteMissing {
		reply(w, http.StatusInternalServerError, map[string]string{"error": "no such row"})
		return
	}
	reply(w, http.StatusNotFound, map[string]string{"error": "key not found"})
}

func (y *toy) get(w http.ResponseWriter, r *http.Request) {
	y.mu.Lock()
	defer y.mu.Unlock()
	hash := r.PathValue("hash")
	k := y.keys[hash]
	if k == nil {
		y.missing(w)
		return
	}
	reply(w, http.StatusOK, map[string]any{"data": y.view(hash, k)})
}

func (y *toy) patch(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Disabled *bool `json:"disabled"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	y.mu.Lock()
	defer y.mu.Unlock()
	hash := r.PathValue("hash")
	k := y.keys[hash]
	if k == nil {
		y.missing(w)
		return
	}
	if req.Disabled != nil {
		k.disabled = *req.Disabled
	}
	v := y.view(hash, k)
	if y.faultDisableEcho {
		v["disabled"] = false
	}
	reply(w, http.StatusOK, map[string]any{"data": v})
}

func (y *toy) remove(w http.ResponseWriter, r *http.Request) {
	y.mu.Lock()
	defer y.mu.Unlock()
	hash := r.PathValue("hash")
	if y.keys[hash] == nil {
		y.missing(w)
		return
	}
	delete(y.keys, hash)
	for i, h := range y.order {
		if h == hash {
			y.order = append(y.order[:i], y.order[i+1:]...)
			break
		}
	}
	if y.faultSilentDelete {
		reply(w, http.StatusOK, map[string]any{})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (y *toy) chat(w http.ResponseWriter, r *http.Request) {
	var req struct {
		MaxTokens int64 `json:"max_tokens"`
		Stream    bool  `json:"stream"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	plain := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	y.mu.Lock()
	var k *toyKey
	for _, c := range y.keys {
		if c.plain == plain {
			k = c
		}
	}
	// The limit is compared with spend recorded so far. Requests that are
	// still being answered have recorded nothing.
	status := http.StatusOK
	switch {
	case k == nil || k.disabled || !time.Now().Before(k.expires):
		status = http.StatusUnauthorized
	case k.usage >= k.limit:
		status = http.StatusPaymentRequired
	}
	y.mu.Unlock()
	if status != http.StatusOK {
		reply(w, status, map[string]string{"error": "key refused"})
		return
	}
	const promptTokens = 20
	usage := map[string]any{"prompt_tokens": promptTokens, "completion_tokens": req.MaxTokens}
	if req.Stream {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"1\"}}]}\n\n")
		_ = http.NewResponseController(w).Flush()
		time.Sleep(y.latency)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"2\"}}]}\n\ndata: [DONE]\n\n")
	} else {
		time.Sleep(y.latency)
		reply(w, http.StatusOK, map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "1 2"}}},
			"usage":   usage,
		})
	}
	// Spend is recorded only now, after the answer.
	y.mu.Lock()
	k.usage += (promptTokens*toyInput + float64(req.MaxTokens)*toyOutput) / 1e6
	y.mu.Unlock()
}

func toyConfig(base string) Config {
	return Config{
		Base: base, ManagementKey: toyMgmtKey,
		InferenceBase: base + "/v1", Model: toyModel,
		InputUSDPerMTok: toyInput, OutputUSDPerMTok: toyOutput,
		MaxTokens: 256, Parallel: 8, Grace: 50 * time.Millisecond, ExpiryLead: 2 * time.Second,
	}
}

func byName(t *testing.T, results []Result) map[string]Result {
	t.Helper()
	out := map[string]Result{}
	for _, r := range results {
		t.Logf("%v  %-26s %s", r.OK, r.Name, r.Detail)
		out[r.Name] = r
	}
	return out
}

// The toy passes every level-one check, so level one alone says nothing
// about money. Level two catches it: eight parallel requests all pass a
// limit that covers two, and the cost of a stream that was in flight at the
// disable is recorded after the usage read that serverd settles on.
func TestToyIssuerPassesLevelOneAndFailsTheMoneyChecks(t *testing.T) {
	cfg := toyConfig(newToy(t, nil).URL)
	one := byName(t, LevelOne(context.Background(), cfg))
	if len(one) != 10 {
		t.Fatalf("level one ran %d checks, want 10", len(one))
	}
	for name, r := range one {
		if !r.OK {
			t.Errorf("level one %s failed against the toy: %s", name, r.Detail)
		}
	}
	two := byName(t, LevelTwo(context.Background(), cfg))
	if r := two["cap-parallel"]; r.OK || !strings.Contains(r.Detail, "overspend") || !strings.Contains(r.Detail, "8 of 8 parallel requests served") {
		t.Errorf("cap-parallel = %+v, want an overspend failure with all 8 requests served", r)
	}
	if r := two["usage-final-after-disable"]; r.OK || !strings.Contains(r.Detail, "usage was 0.000000000 USD at the read") {
		t.Errorf("usage-final-after-disable = %+v, want a failure with zero usage at the read", r)
	}
	for _, name := range []string{"disabled-key-refused", "expired-key-refused"} {
		if r := two[name]; !r.OK {
			t.Errorf("%s = %+v, want a pass: the toy does refuse such keys", name, r)
		}
	}
}

// Each fault breaks one thing serverd checks, and exactly the named
// level-one check must fail for it.
func TestLevelOneCatchesEachFault(t *testing.T) {
	cases := []struct {
		check  string
		mutate func(*toy)
	}{
		{"auth", func(y *toy) { y.faultOpenMgmt = true }},
		{"create", func(y *toy) { y.faultRoundLimit = true }},
		{"create", func(y *toy) { y.faultMoveExpiry = true }},
		{"create", func(y *toy) { y.faultNoBYOK = true }},
		{"get", func(y *toy) { y.faultNoBYOKUsage = true }},
		{"list", func(y *toy) { y.faultIgnoreOffset = true }},
		{"list", func(y *toy) { y.faultNullName = true }},
		{"disable", func(y *toy) { y.faultDisableEcho = true }},
		{"delete", func(y *toy) { y.faultSilentDelete = true }},
		{"delete-again", func(y *toy) { y.faultDeleteMissing = true }},
	}
	for i, tc := range cases {
		t.Run(fmt.Sprintf("%d-%s", i, tc.check), func(t *testing.T) {
			results := byName(t, LevelOne(context.Background(), toyConfig(newToy(t, tc.mutate).URL)))
			if r, ran := results[tc.check]; !ran || r.OK {
				t.Fatalf("check %s did not fail: %+v", tc.check, r)
			}
		})
	}
}

// The four fields serverd declares as a plain string or bool may be missing
// and may not be null; the four it declares as Option may be either.
func TestKeyObjectRefusesTheNullsServerdRefuses(t *testing.T) {
	for _, field := range []string{"hash", "name", "include_byok_in_limit", "disabled"} {
		var page []keyData
		err := json.Unmarshal([]byte(`[{"hash": "a", "name": "n"}, {"`+field+`": null}]`), &page)
		if null := nullField(""); !errors.As(err, &null) || string(null) != field {
			t.Errorf("a null %s: error %v, want the null reported", field, err)
		}
	}
	var d keyData
	if err := json.Unmarshal([]byte(`{"usage": null, "byok_usage": null, "limit": null, "expires_at": null}`), &d); err != nil {
		t.Errorf("missing plain fields and null optional fields: %v, want no error", err)
	}
}

func TestMainUsageErrors(t *testing.T) {
	env := func(string) string { return toyMgmtKey }
	for name, args := range map[string][]string{
		"no base":              {},
		"stray argument":       {"--base", "http://127.0.0.1:1", "extra"},
		"level two, no model":  {"--base", "http://127.0.0.1:1", "--inference-base", "http://127.0.0.1:1/v1"},
		"level two, no price":  {"--base", "http://127.0.0.1:1", "--inference-base", "http://127.0.0.1:1/v1", "--model", "m"},
		"level two, short key": {"--base", "http://127.0.0.1:1", "--inference-base", "http://127.0.0.1:1/v1", "--model", "m", "--output-usd-per-mtok", "1", "--expiry-lead", "1s"},
	} {
		if code := Main(args, env, io.Discard, io.Discard); code != 2 {
			t.Errorf("%s: exit code %d, want 2", name, code)
		}
	}
	if code := Main([]string{"--base", "http://127.0.0.1:1"}, func(string) string { return "" }, io.Discard, io.Discard); code != 2 {
		t.Errorf("no management key: exit code %d, want 2", code)
	}
}

// The command stops after a failed level one and exits 1.
func TestMainStopsAfterAFailedLevelOne(t *testing.T) {
	srv := newToy(t, func(y *toy) { y.faultMoveExpiry = true })
	var out strings.Builder
	code := Main([]string{"--base", srv.URL, "--inference-base", srv.URL + "/v1", "--model", toyModel, "--output-usd-per-mtok", "2"},
		func(string) string { return toyMgmtKey }, &out, io.Discard)
	if code != 1 || !strings.Contains(out.String(), "FAIL  create") || !strings.Contains(out.String(), "Level two was not run") || strings.Contains(out.String(), "cap-parallel") {
		t.Fatalf("exit code %d, output:\n%s", code, out.String())
	}
}
