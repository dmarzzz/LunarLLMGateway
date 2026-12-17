package keyd

import (
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"
)

// The management API must satisfy what zkapi serverd's direct key mode
// checks (docs/VERIFIER_SPEC.md §2.4; crates/zkapi-serverd/src/openrouter.rs).

var keyDataFields = []string{"byok_usage", "created_at", "disabled", "expires_at", "hash", "include_byok_in_limit", "limit", "name", "usage"}

func assertKeyData(t *testing.T, v any) map[string]any {
	t.Helper()
	data, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("data is not an object: %#v", v)
	}
	var got []string
	for k := range data {
		got = append(got, k)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(keyDataFields, ",") {
		t.Fatalf("data fields = %v, want %v", got, keyDataFields)
	}
	if h, _ := data["hash"].(string); !validHash(h) {
		t.Fatalf("hash %q is not 64 lowercase hex", h)
	}
	for _, f := range []string{"usage", "byok_usage"} {
		u := num(t, data[f])
		if math.IsNaN(u) || math.IsInf(u, 0) || u < 0 {
			t.Fatalf("%s = %v, want finite and >= 0", f, u)
		}
	}
	if _, ok := data["disabled"].(bool); !ok {
		t.Fatalf("disabled is not a bool: %#v", data["disabled"])
	}
	if _, err := time.Parse(time.RFC3339Nano, data["created_at"].(string)); err != nil {
		t.Fatalf("created_at: %v", err)
	}
	return data
}

// openrouterExpiryMatches mirrors openrouter.rs openrouter_expiry_matches.
func openrouterExpiryMatches(actual, expected string) bool {
	if actual == expected {
		return true
	}
	prefix, ok := strings.CutSuffix(expected, "Z")
	return ok && actual == prefix+".000Z"
}

func TestContractCreateGetPatchDelete(t *testing.T) {
	h := newHarness(t, nil)
	const limit = 0.75
	const expires = "2030-08-12T20:23:54Z"
	status, out := h.mgmt("POST", "/v1/keys", map[string]any{
		"name": "zkapi-lease-1", "limit": limit, "expires_at": expires, "include_byok_in_limit": true,
	})
	if status != http.StatusCreated {
		t.Fatalf("create status %d", status)
	}
	if len(out) != 2 {
		t.Fatalf("create top-level fields = %v, want key and data", out)
	}
	key, _ := out["key"].(string)
	if key == "" || !strings.HasPrefix(key, keyPrefix) || len(key) != len(keyPrefix)+64 {
		t.Fatalf("key %q malformed", key)
	}
	data := assertKeyData(t, out["data"])
	hash := data["hash"].(string)
	if hash != hashKey(key) {
		t.Fatal("hash is not sha256(key)")
	}
	// openrouter.rs:135-138: limit within max(EPSILON, limit*1e-9).
	if got := num(t, data["limit"]); math.Abs(got-limit) > math.Max(2.220446049250313e-16, limit*1e-9) || got != limit {
		t.Fatalf("limit = %v, want %v", got, limit)
	}
	if got := data["expires_at"].(string); got != expires || !openrouterExpiryMatches(got, expires) {
		t.Fatalf("expires_at = %q, want %q", got, expires)
	}
	if data["include_byok_in_limit"] != true {
		t.Fatal("include_byok_in_limit not true")
	}
	if data["name"] != "zkapi-lease-1" || data["disabled"] != false || num(t, data["usage"]) != 0 || num(t, data["byok_usage"]) != 0 {
		t.Fatalf("create data = %v", data)
	}

	status, out = h.mgmt("GET", "/v1/keys/"+hash, nil)
	if status != http.StatusOK {
		t.Fatalf("get status %d", status)
	}
	if len(out) != 1 {
		t.Fatalf("get top-level = %v", out)
	}
	data = assertKeyData(t, out["data"])
	if data["hash"] != hash || data["expires_at"] != expires || num(t, data["limit"]) != limit || data["disabled"] != false {
		t.Fatalf("get data = %v", data)
	}

	status, out = h.mgmt("PATCH", "/v1/keys/"+hash, map[string]any{"disabled": true})
	if status != http.StatusOK {
		t.Fatalf("patch status %d", status)
	}
	data = assertKeyData(t, out["data"])
	if data["disabled"] != true {
		t.Fatalf("patch data.disabled = %v, want true (openrouter.rs disable_key)", data["disabled"])
	}
	status, out = h.mgmt("GET", "/v1/keys/"+hash, nil)
	if status != http.StatusOK || assertKeyData(t, out["data"])["disabled"] != true {
		t.Fatalf("get after patch: %d %v", status, out)
	}

	status, out = h.mgmt("DELETE", "/v1/keys/"+hash, nil)
	if status != http.StatusOK || len(out) != 1 || out["deleted"] != true {
		t.Fatalf("delete: %d %v, want 200 {deleted:true}", status, out)
	}
	for _, m := range []string{"DELETE", "GET", "PATCH"} {
		var body any
		if m == "PATCH" {
			body = map[string]any{"disabled": true}
		}
		status, out = h.mgmt(m, "/v1/keys/"+hash, body)
		if status != http.StatusNotFound {
			t.Fatalf("%s after delete: %d, want 404", m, status)
		}
		assertError(t, out, http.StatusNotFound)
	}
}

func assertError(t *testing.T, out map[string]any, code int) {
	t.Helper()
	e, ok := out["error"].(map[string]any)
	if !ok {
		t.Fatalf("no error object: %v", out)
	}
	if m, _ := e["message"].(string); m == "" {
		t.Fatalf("error without message: %v", e)
	}
	if int(num(t, e["code"])) != code {
		t.Fatalf("error code = %v, want %d", e["code"], code)
	}
}

func TestContractDeleteWithoutDisable(t *testing.T) {
	h := newHarness(t, nil)
	_, hash := h.createKey(1, testExpiry)
	status, out := h.mgmt("DELETE", "/v1/keys/"+hash, nil)
	if status != http.StatusOK || out["deleted"] != true {
		t.Fatalf("delete: %d %v", status, out)
	}
}

func TestContractExpiresAtEchoByteIdentical(t *testing.T) {
	h := newHarness(t, nil)
	for _, exp := range []string{"2031-02-03T04:05:06Z", "2031-02-03T04:05:06.000Z", "2031-02-03T04:05:06.123456789Z", "2031-02-03T05:05:06+01:00"} {
		status, out := h.mgmt("POST", "/v1/keys", map[string]any{"name": "e", "limit": 1, "expires_at": exp, "include_byok_in_limit": true})
		if status != http.StatusCreated {
			t.Fatalf("%s: status %d", exp, status)
		}
		data := assertKeyData(t, out["data"])
		if data["expires_at"] != exp {
			t.Fatalf("create expires_at = %q, want byte-identical %q", data["expires_at"], exp)
		}
		_, out = h.mgmt("GET", "/v1/keys/"+data["hash"].(string), nil)
		if got := out["data"].(map[string]any)["expires_at"]; got != exp {
			t.Fatalf("get expires_at = %q, want %q", got, exp)
		}
	}
}

func TestContractLimitEchoExact(t *testing.T) {
	h := newHarness(t, nil)
	for _, limit := range []float64{0.1234567, 1, 0.000001, 1e-9, 123.456, 0.30000000000000004} {
		status, out := h.mgmt("POST", "/v1/keys", map[string]any{"name": "l", "limit": limit, "expires_at": testExpiry, "include_byok_in_limit": true})
		if status != http.StatusCreated {
			t.Fatalf("%v: status %d", limit, status)
		}
		if got := num(t, assertKeyData(t, out["data"])["limit"]); got != limit {
			t.Fatalf("limit echo %v, want %v", got, limit)
		}
	}
}

func TestContractIncludeBYOKAsSent(t *testing.T) {
	h := newHarness(t, nil)
	status, out := h.mgmt("POST", "/v1/keys", map[string]any{"name": "b", "limit": 1, "expires_at": testExpiry, "include_byok_in_limit": false})
	if status != http.StatusCreated || out["data"].(map[string]any)["include_byok_in_limit"] != false {
		t.Fatalf("include_byok_in_limit false not echoed: %d %v", status, out)
	}
}

func TestContractCreateValidation(t *testing.T) {
	h := newHarness(t, nil)
	cases := map[string]string{
		"missing name":   `{"limit":1,"expires_at":"2099-01-01T00:00:00Z"}`,
		"empty name":     `{"name":"","limit":1,"expires_at":"2099-01-01T00:00:00Z"}`,
		"missing limit":  `{"name":"n","expires_at":"2099-01-01T00:00:00Z"}`,
		"null limit":     `{"name":"n","limit":null,"expires_at":"2099-01-01T00:00:00Z"}`,
		"zero limit":     `{"name":"n","limit":0,"expires_at":"2099-01-01T00:00:00Z"}`,
		"negative limit": `{"name":"n","limit":-1,"expires_at":"2099-01-01T00:00:00Z"}`,
		"string limit":   `{"name":"n","limit":"1","expires_at":"2099-01-01T00:00:00Z"}`,
		"missing expiry": `{"name":"n","limit":1}`,
		"bad expiry":     `{"name":"n","limit":1,"expires_at":"tomorrow"}`,
		"past expiry":    `{"name":"n","limit":1,"expires_at":"2001-01-01T00:00:00Z"}`,
		"not json":       `nope`,
	}
	for name, body := range cases {
		status, out := h.mgmt("POST", "/v1/keys", body)
		if status != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", name, status)
			continue
		}
		assertError(t, out, http.StatusBadRequest)
	}
	if n := len(h.store.list()); n != 0 {
		t.Fatalf("%d keys created by invalid requests", n)
	}
}

func TestContractListOffsetPaging(t *testing.T) {
	h := newHarness(t, nil)
	const total = 105
	want := map[string]bool{}
	for i := 0; i < total; i++ {
		status, out := h.mgmt("POST", "/v1/keys", map[string]any{"name": fmt.Sprintf("k%d", i), "limit": 1, "expires_at": testExpiry, "include_byok_in_limit": true})
		if status != http.StatusCreated {
			t.Fatal(status)
		}
		want[out["data"].(map[string]any)["hash"].(string)] = true
	}
	// Delete one: it must vanish from the listing.
	var deleted string
	for hsh := range want {
		deleted = hsh
		break
	}
	if status, _ := h.mgmt("DELETE", "/v1/keys/"+deleted, nil); status != http.StatusOK {
		t.Fatal(status)
	}
	delete(want, deleted)

	// Page exactly like openrouter.rs key_hashes_named: offset += len(data)
	// until an empty page.
	seen := map[string]bool{}
	offset := 0
	for pages := 0; ; pages++ {
		if pages > 10 {
			t.Fatal("listing never ended")
		}
		status, out := h.mgmt("GET", fmt.Sprintf("/v1/keys?offset=%d", offset), nil)
		if status != http.StatusOK || len(out) != 1 {
			t.Fatalf("list: %d %v", status, out)
		}
		data, ok := out["data"].([]any)
		if !ok {
			t.Fatalf("list data is not an array: %#v", out["data"])
		}
		if len(data) == 0 {
			break
		}
		for _, d := range data {
			kd := assertKeyData(t, d)
			if seen[kd["hash"].(string)] {
				t.Fatal("duplicate key across pages")
			}
			seen[kd["hash"].(string)] = true
		}
		offset += len(data)
	}
	if len(seen) != len(want) {
		t.Fatalf("listed %d keys, want %d", len(seen), len(want))
	}
	for hsh := range want {
		if !seen[hsh] {
			t.Fatal("a live key was not listed")
		}
	}
	// Past the end: {"data":[]}, never null.
	if got := h.rawBody("GET", "/v1/keys?offset=100000", testMgmtKey); got != `{"data":[]}` {
		t.Fatalf("past-the-end list = %s", got)
	}
	if status, out := h.mgmt("GET", "/v1/keys?offset=-1", nil); status != http.StatusBadRequest {
		t.Fatalf("negative offset: %d %v", status, out)
	}
}

func TestContractMgmtAuth(t *testing.T) {
	h := newHarness(t, nil)
	_, hash := h.createKey(1, testExpiry)
	routes := []struct{ method, path string }{
		{"POST", "/v1/keys"}, {"GET", "/v1/keys"}, {"GET", "/v1/keys/" + hash},
		{"PATCH", "/v1/keys/" + hash}, {"DELETE", "/v1/keys/" + hash},
	}
	headers := map[string]string{
		"missing":    "",
		"wrong":      "Bearer not-the-key",
		"prefix":     "Bearer " + testMgmtKey[:len(testMgmtKey)-1],
		"non-bearer": "Basic " + testMgmtKey,
		"bare":       testMgmtKey,
		"lowercase":  "bearer " + testMgmtKey,
	}
	for _, rt := range routes {
		for name, hdr := range headers {
			req, _ := http.NewRequest(rt.method, h.ts.URL+rt.path, strings.NewReader(`{"name":"x","limit":1,"expires_at":"2099-01-01T00:00:00Z","disabled":true}`))
			if hdr != "" {
				req.Header.Set("Authorization", hdr)
			}
			resp, err := h.ts.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s %s with %s auth: %d, want 401", rt.method, rt.path, name, resp.StatusCode)
			}
		}
	}
	// An issued inference key is not a management key.
	key, _ := h.createKey(1, testExpiry)
	if status, _ := h.do("GET", "/v1/keys", key, nil); status != http.StatusUnauthorized {
		t.Fatalf("inference key on management API: %d", status)
	}
	// Nothing was changed by the rejected calls.
	k, err := h.store.get(hash)
	if err != nil || k.Disabled {
		t.Fatalf("rejected calls changed the key: %v %+v", err, k)
	}
}

func TestContractUnknownAndMalformedHash404(t *testing.T) {
	h := newHarness(t, nil)
	for _, p := range []string{strings.Repeat("a", 64), "not-a-hash", strings.Repeat("A", 64), strings.Repeat("a", 63)} {
		for _, m := range []string{"GET", "PATCH", "DELETE"} {
			var body any
			if m == "PATCH" {
				body = map[string]any{"disabled": true}
			}
			status, out := h.mgmt(m, "/v1/keys/"+p, body)
			if status != http.StatusNotFound {
				t.Fatalf("%s %s: %d, want 404", m, p, status)
			}
			assertError(t, out, http.StatusNotFound)
		}
	}
}

func TestContractPolicyRoutes(t *testing.T) {
	h := newHarness(t, nil)
	resp := h.raw("GET", "/chat/model-tickets", "", nil)
	resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content-type %q", ct)
	}
	status, out := h.do("GET", "/chat/model-tickets", "", nil)
	if status != http.StatusOK || len(out) != 2 || num(t, out[testModel]) != 1 || num(t, out["other-model"]) != 25 {
		t.Fatalf("model-tickets: %d %v", status, out)
	}
	status, out = h.do("GET", "/chat/pinned-models", "", nil)
	dm, ok := out["disabled_models"].([]any)
	if status != http.StatusOK || !ok || len(dm) != 1 || dm[0] != "retired-model" {
		t.Fatalf("pinned-models: %d %v", status, out)
	}
	status, out = h.do("GET", "/v1/models", "", nil)
	data, _ := out["data"].([]any)
	if status != http.StatusOK || out["object"] != "list" || len(data) != 2 {
		t.Fatalf("models: %d %v", status, out)
	}
	first := data[0].(map[string]any)
	if first["id"] != "other-model" || first["object"] != "model" || first["owned_by"] != "keyd" || num(t, first["created"]) != 0 {
		t.Fatalf("models[0] = %v", first)
	}
	if data[1].(map[string]any)["id"] != testModel {
		t.Fatalf("models not sorted: %v", data)
	}
}

func TestContractPolicyEmptyDisabledIsArray(t *testing.T) {
	h := newHarness(t, func(c *Config) { c.DisabledModels = nil; c.applyDefaults(); c.Tiers = nil })
	if got := h.rawBody("GET", "/chat/pinned-models", ""); got != `{"disabled_models":[]}` {
		t.Fatalf("pinned-models = %s", got)
	}
	// No tiers configured: every priced model is published at tier 1.
	_, out := h.do("GET", "/chat/model-tickets", "", nil)
	if len(out) != 3 || num(t, out[testModel]) != 1 {
		t.Fatalf("default tiers = %v", out)
	}
}

func TestContractModelsPrivate(t *testing.T) {
	h := newHarness(t, func(c *Config) { f := false; c.ModelsPublic = &f })
	if status, _ := h.do("GET", "/v1/models", "", nil); status != http.StatusUnauthorized {
		t.Fatalf("private models without key: %d", status)
	}
	key, _ := h.createKey(1, testExpiry)
	if status, _ := h.do("GET", "/v1/models", key, nil); status != http.StatusOK {
		t.Fatalf("private models with key: %d", status)
	}
}
