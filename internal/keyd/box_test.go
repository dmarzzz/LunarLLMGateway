package keyd

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"golang.org/x/crypto/nacl/box"
)

func TestBoxedChat(t *testing.T) {
	const prompt, answer = "PRIVATE-QUESTION-345", "PRIVATE-ANSWER-912"
	h := newHarness(t, func(c *Config) { c.DefaultMaxTokens = 4096 })
	h.up.set(func(b *upstreamBehavior) { b.content = answer })
	key, hash := h.createKey(1, testExpiry)
	other, otherHash := h.createKey(1, testExpiry)

	// Use only the public HTTP interface, as a client would.
	pub, err := hex.DecodeString(h.rawBody("GET", "/v1/lunar-key", ""))
	if err != nil || len(pub) != 32 {
		t.Fatal("invalid public key")
	}
	server := (*[32]byte)(pub)
	client, secret, err := box.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	turns := []map[string]string{
		{"role": "user", "content": "first"},
		{"role": "assistant", "content": "second"},
		{"role": "user", "content": prompt},
	}
	seal := func(expires int64) string {
		msg := mustJSON(t, map[string]any{"model": testModel, "expires": expires, "messages": turns})
		msg = append(msg, bytes.Repeat([]byte{' '}, 1024-len(msg))...)
		var nonce [24]byte
		rand.Read(nonce[:])
		wire := box.Seal(append(client[:], nonce[:]...), msg, &nonce, server, secret)
		return "lunar-v1:" + base64.StdEncoding.EncodeToString(wire)
	}
	send := func(bearer string, req map[string]any, want int) []byte {
		t.Helper()
		resp := h.raw("POST", "/v1/chat/completions", bearer, req)
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want || !json.Valid(data) {
			t.Fatalf("status %d, want %d, body %s, err %v", resp.StatusCode, want, data, err)
		}
		for _, s := range []string{prompt, answer, "upstream-detail", `"usage"`, "prompt_tokens", "completion_tokens"} {
			if bytes.Contains(data, []byte(s)) || strings.Contains(h.logs.String(), s) {
				t.Fatalf("response or logs contain %q", s)
			}
		}
		return data
	}

	now := h.srv.now().Unix()
	content := seal(now + 120)
	wire, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(content, "lunar-v1:"))
	wire[len(wire)-1] ^= 1
	send(key, chatBody(testModel, "lunar-v1:"+base64.StdEncoding.EncodeToString(wire), false), 400)
	send(key, chatBody(testModel, seal(now-1), false), 400)
	send(key, chatBody(testModel, seal(now+600), false), 400)
	send(key, chatBody("other-model", content, false), 400)
	send(key, chatBody(testModel, content, true), 400)
	send("", chatBody(testModel, content, false), 401)

	req := chatBody(testModel, content, false)
	req["tools"], req["max_tokens"], req["reasoning_effort"] = []string{"injected"}, 1, "high"
	data := send(key, req, 200)
	send(other, req, 400) // Replays must also fail across leases.
	sent := h.up.recorded()
	want := mustJSON(t, map[string]any{"model": testModel, "messages": turns, "stream": false, "max_tokens": 2048, "reasoning_effort": "low"})
	if len(sent) != 1 || !bytes.Equal(mustJSON(t, sent[0].Body), want) {
		t.Fatalf("unexpected upstream requests: %+v", sent)
	}
	var reply struct{ Choices []struct{ Message textTurn } }
	if json.Unmarshal(data, &reply) != nil || len(reply.Choices) != 1 {
		t.Fatal("invalid encrypted completion")
	}
	m := reply.Choices[0].Message
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(m.Content, "lunar-v1:"))
	if m.Role != "assistant" || !strings.HasPrefix(m.Content, "lunar-v1:") || err != nil || len(raw) != 24+box.Overhead+1024 {
		t.Fatal("invalid reply framing")
	}
	plain, ok := box.Open(nil, raw[24:], (*[24]byte)(raw), server, secret)
	var got map[string]any
	if !ok || json.Unmarshal(plain, &got) != nil || len(got) != 4 || got["text"] != answer || got["input"] != 10.0 || got["output"] != 5.0 || got["truncated"] != false {
		t.Fatalf("unexpected decrypted reply: %s", plain)
	}
	check := func(hash string, want int64) {
		t.Helper()
		if u, r, _ := h.usageNano(hash); u != want || r != 0 {
			t.Fatalf("usage %d, reserved %d, want %d and 0", u, r, want)
		}
	}
	const charge = 10*nanoIn + 5*nanoOut
	check(hash, charge)
	check(otherHash, 0)

	h.up.set(func(b *upstreamBehavior) {
		b.status, b.errBody = 400, `{"error":{"message":"upstream-detail `+prompt+`"}}`
	})
	send(key, chatBody(testModel, seal(now+120), false), 502)
	check(hash, charge)
	h.up.set(func(b *upstreamBehavior) { b.status, b.noUsage = 0, true })
	send(key, chatBody(testModel, seal(now+120), false), 502)
	check(hash, charge+newRate(h.cfg.Prices[testModel]).worstCase(len(want), 2048))
}
