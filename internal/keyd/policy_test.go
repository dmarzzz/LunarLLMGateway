package keyd

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReadinessRequiresEnabledModels(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{"ok", `{"data":[{"id":"test-model"},{"id":"other-model"}]}`, 200},
		{"missing", `{"data":[{"id":"test-model"}]}`, 503},
		{"malformed", "oops", 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer upstream" {
					t.Errorf("unexpected upstream request")
				}
				io.WriteString(w, tc.body)
			}))
			h := newHarness(t, func(c *Config) { c.UpstreamBase = up.URL + "/v1"; c.UpstreamKey = "upstream" })
			if got, _ := h.do("GET", "/readyz", "caller", nil); got != tc.want {
				t.Errorf("got %d, want %d", got, tc.want)
			}
			up.Close()
			for path, want := range map[string]int{"/healthz": 200, "/v1/models": 200, "/readyz": 503} {
				if got, _ := h.do("GET", path, "", nil); got != want {
					t.Errorf("%s got %d, want %d", path, got, want)
				}
			}
		})
	}
}
