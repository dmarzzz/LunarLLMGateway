package keyd

import (
	"io"
	"net/http"
	"testing"
)

// TestProxyDropsUserField: "user" is a value the client chooses, so it would
// work as an identifier in the model server's logs and in any router that
// keys on it. keyd drops it; the request itself still goes through.
func TestProxyDropsUserField(t *testing.T) {
	h := newHarness(t, nil)
	key, _ := h.createKey(1, testExpiry)
	for i, stream := range []bool{false, true} {
		body := chatBody(testModel, "hi", stream)
		body["user"] = "stable-id"
		resp := h.raw("POST", "/v1/chat/completions", key, body)
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("stream=%v: status %d", stream, resp.StatusCode)
		}
		sent := h.up.recorded()[i].Body
		if v, ok := sent["user"]; ok {
			t.Errorf("stream=%v: user forwarded upstream: %v", stream, v)
		}
		if sent["messages"] == nil {
			t.Errorf("stream=%v: messages missing upstream: %v", stream, sent)
		}
	}
}
