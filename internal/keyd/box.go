package keyd

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"sync"

	"golang.org/x/crypto/nacl/box"
)

// A fresh NaCl key per process. Only the public half goes to the attester.
// A restart drops the replay cache and also invalidates every outstanding box.
type chatBoxes struct {
	public, secret *[32]byte
	mu             sync.Mutex
	seen           map[[32]byte]int64
}

func newChatBoxes() *chatBoxes {
	pub, sec, err := box.GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	return &chatBoxes{public: pub, secret: sec, seen: make(map[[32]byte]int64)}
}

func (b *chatBoxes) publicKey(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(hex.EncodeToString(b.public[:])))
}

const boxPrefix = "lunar-v1:"

type textTurn struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// The outer fields travel through an untrusted OpenAI-compatible client.
// Only the authenticated inner turns and the fixed policy reach the model.
func (b *chatBoxes) open(raw []byte, now int64) ([]byte, *[32]byte, bool) {
	var outer struct {
		Model    string
		Messages []textTurn
		Stream   bool
	}
	if json.Unmarshal(raw, &outer) != nil || len(outer.Messages) != 1 || !strings.HasPrefix(outer.Messages[0].Content, boxPrefix) {
		return raw, nil, true
	}
	data := outer.Messages[0].Content[len(boxPrefix):]
	if outer.Stream || outer.Messages[0].Role != "user" || len(data) > 34000 {
		return nil, nil, false
	}
	wire, err := base64.StdEncoding.Strict().DecodeString(data)
	const overhead = 32 + 24 + box.Overhead
	if err != nil || len(wire) <= overhead || (len(wire)-overhead)%1024 != 0 {
		return nil, nil, false
	}
	peer := (*[32]byte)(wire[:32])
	plain, ok := box.Open(nil, wire[56:], (*[24]byte)(wire[32:56]), peer, b.secret)
	var req struct {
		Model    string
		Expires  int64
		Messages []textTurn
	}
	if !ok || json.Unmarshal(plain, &req) != nil || req.Model != outer.Model || req.Expires <= now || req.Expires > now+240 || len(req.Messages) > 9 || len(req.Messages)%2 != 1 {
		return nil, nil, false
	}
	for i, m := range req.Messages {
		if m.Role != [2]string{"user", "assistant"}[i%2] || strings.TrimSpace(m.Content) == "" || (i%2 == 0 && len([]rune(m.Content)) > 2000) {
			return nil, nil, false
		}
	}
	// Never log or persist message data. Deduplicate across leases and drop
	// expired entries. Reject on saturation rather than evicting a live entry.
	id := sha256.Sum256(wire[32:])
	b.mu.Lock()
	defer b.mu.Unlock()
	for k, t := range b.seen {
		if t <= now {
			delete(b.seen, k)
		}
	}
	if _, used := b.seen[id]; used || len(b.seen) >= 4096 {
		return nil, nil, false
	}
	b.seen[id] = req.Expires
	body, err := json.Marshal(map[string]any{"model": req.Model, "messages": req.Messages, "stream": false, "max_tokens": 2048, "reasoning_effort": "low"})
	return body, peer, err == nil
}

// Return a new envelope from allowlisted fields. No raw upstream bytes,
// reasoning traces, errors, token counts or headers go back to the proxy.
func (b *chatBoxes) reply(data []byte, peer *[32]byte) ([]byte, bool) {
	var result struct {
		Choices []struct {
			Message textTurn
			Finish  string `json:"finish_reason"`
		}
		Usage *chatUsage
	}
	if json.Unmarshal(data, &result) != nil || len(result.Choices) != 1 || result.Usage == nil {
		return nil, false
	}
	c := result.Choices[0]
	answer := map[string]any{"text": c.Message.Content, "input": result.Usage.PromptTokens, "output": result.Usage.CompletionTokens, "truncated": c.Finish == "length"}
	if strings.TrimSpace(c.Message.Content) == "" {
		answer = map[string]any{"error": "length"}
	}
	msg, err := json.Marshal(answer)
	if err != nil || len(msg) > 95*1024 {
		return nil, false
	}
	msg = append(msg, bytes.Repeat([]byte{' '}, (-len(msg))&1023)...)
	var nonce [24]byte
	rand.Read(nonce[:])
	sealed := box.Seal(nonce[:], msg, &nonce, peer, b.secret)
	content := boxPrefix + base64.StdEncoding.EncodeToString(sealed)
	out, err := json.Marshal(map[string]any{"object": "chat.completion", "choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": textTurn{"assistant", content}}}})
	return out, err == nil
}
