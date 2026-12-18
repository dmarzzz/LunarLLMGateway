package keyd

import (
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestRoundCostUp(t *testing.T) {
	tiny := newRate(Price{InputUSDPerMTok: 1e-6, OutputUSDPerMTok: 1e-6})
	if tiny.inPico != 1 || tiny.outPico != 1 {
		t.Fatalf("tiny rate %+v", tiny)
	}
	if got := tiny.cost(1, 0); got != 1 {
		t.Fatalf("1 token at a tiny price costs %d nano, want 1", got)
	}
	tinier := newRate(Price{InputUSDPerMTok: 1e-12})
	if tinier.inPico != 1 {
		t.Fatal("non-zero price rounded down to free")
	}
	free := newRate(Price{})
	if free.cost(1000, 1000) != 0 {
		t.Fatal("free model charged")
	}
	r := newRate(Price{InputUSDPerMTok: 0.2, OutputUSDPerMTok: 0.6})
	if r.inPico != 200_000 || r.outPico != 600_000 {
		t.Fatalf("rate %+v", r)
	}
	// 10 prompt + 5 completion = 2e6 + 3e6 pico = 5000 nano exactly.
	if got := r.cost(10, 5); got != 5000 {
		t.Fatalf("cost = %d, want 5000", got)
	}
	// 1 input token at 0.2 USD/Mtok = 200000 pico = 200 nano exactly.
	if got := r.cost(1, 0); got != 200 {
		t.Fatalf("cost = %d, want 200", got)
	}
	odd := newRate(Price{InputUSDPerMTok: 0.0015})
	if odd.inPico != 1500 || odd.cost(1, 0) != 2 || odd.cost(2, 0) != 3 {
		t.Fatalf("1500 pico/token: %d %d", odd.cost(1, 0), odd.cost(2, 0))
	}
	if got := r.cost(math.MaxInt64, 1); got != math.MaxInt64 {
		t.Fatalf("overflow not saturated: %d", got)
	}
	if got := r.cost(-5, -5); got != 0 {
		t.Fatalf("negative tokens charged %d", got)
	}
}

func TestRoundLimitNano(t *testing.T) {
	cases := map[float64]int64{1: 1e9, 0.5: 5e8, 0.000000001: 1, 0.000001: 1000, 0.3: 3e8, 0.1234567: 123456700, 0.0000000019: 1, 2.5e-10: 0, 1e9: 1e18}
	for usdv, want := range cases {
		if got := limitNano(usdv); got != want {
			t.Errorf("limitNano(%v) = %d, want %d", usdv, got, want)
		}
	}
}

func TestRoundLimitEchoedExactly(t *testing.T) {
	h := newHarness(t, nil)
	status, out := h.mgmt("POST", "/v1/keys", map[string]any{"name": "r", "limit": 0.1234567, "expires_at": testExpiry, "include_byok_in_limit": true})
	if status != http.StatusCreated {
		t.Fatal(status)
	}
	data := out["data"].(map[string]any)
	if num(t, data["limit"]) != 0.1234567 {
		t.Fatalf("limit echo = %v", data["limit"])
	}
	_, out = h.mgmt("GET", "/v1/keys/"+data["hash"].(string), nil)
	if num(t, out["data"].(map[string]any)["limit"]) != 0.1234567 {
		t.Fatal("limit changed on GET")
	}
}

func TestWorstCaseMath(t *testing.T) {
	r := newRate(Price{InputUSDPerMTok: 1, OutputUSDPerMTok: 2}) // 1000 / 2000 nano per token
	if got, want := r.worstCase(100, 50), int64((100+promptOverheadTokens)*1000+50*2000); got != want {
		t.Fatalf("worst = %d, want %d", got, want)
	}
	if capTokens(nil, 1024) != 1024 {
		t.Fatal("default cap")
	}
	if capTokens([]int64{16}, 1024) != 16 || capTokens([]int64{5000}, 1024) != 1024 || capTokens([]int64{300, 200}, 1024) != 200 {
		t.Fatal("cap selection")
	}
}

// settleAt settles a reservation at the given actual cost.
func settleAt(r *reservation, actual int64) int64 {
	r.setCharge(actual)
	return r.settle()
}

func TestReserveLimitAndSettleClamp(t *testing.T) {
	s, err := OpenStore(t.TempDir(), NewLogger(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	k, _ := newTestKey(t, 0.000001) // 1000 nano
	if err := s.insert(k); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	r600, err := s.reserve(k.Hash, 600, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.reserve(k.Hash, 401, now); !errors.Is(err, errLimit) {
		t.Fatalf("over-reservation: %v", err)
	}
	r400, err := s.reserve(k.Hash, 400, now)
	if err != nil {
		t.Fatalf("exact fit refused: %v", err)
	}
	// Actual above the reservation is clamped.
	if got := settleAt(r600, 10_000); got != 600 {
		t.Fatalf("clamp: charged %d", got)
	}
	// Negative actual charges nothing.
	if got := settleAt(r400, -3); got != 0 {
		t.Fatalf("negative: charged %d", got)
	}
	u, r, _, _ := s.accounting(k.Hash)
	if u != 600 || r != 0 {
		t.Fatalf("usage %d reserved %d", u, r)
	}
	// Disabling settles what is in flight, at its known cost or else the worst
	// case, and the request's own settlement then changes nothing.
	var stopped int
	stop := func() { stopped++ }
	r300, err := s.reserveCovering(k.Hash, 300, 300, now, stop)
	if err != nil {
		t.Fatal(err)
	}
	r300.setCharge(200)
	r50, err := s.reserveCovering(k.Hash, 50, 50, now, stop)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.setDisabled(k.Hash, true); err != nil || got.UsageNano != 850 || got.ReservedNano != 0 || stopped != 2 {
		t.Fatalf("disable: usage %d reserved %d stopped %d err %v", got.UsageNano, got.ReservedNano, stopped, err)
	}
	if _, err := s.reserve(k.Hash, 1, now); !errors.Is(err, errUnauthorized) {
		t.Fatalf("disabled key reserved: %v", err)
	}
	if a, b := settleAt(r300, 1), settleAt(r50, 1); a != 200 || b != 50 {
		t.Fatalf("late settle returned %d %d", a, b)
	}
	if u, r, _, _ := s.accounting(k.Hash); u != 850 || r != 0 {
		t.Fatalf("after disabled settle: usage %d reserved %d", u, r)
	}
	// Expired keys cannot reserve.
	s.setDisabled(k.Hash, false)
	if _, err := s.reserve(k.Hash, 1, k.ExpiresAt); !errors.Is(err, errUnauthorized) {
		t.Fatalf("expired key reserved: %v", err)
	}
}

func TestLimit402WhenWorstCaseExceeds(t *testing.T) {
	h := newHarness(t, nil)
	// test-model: 1000 nano/input token, 2000 nano/output token. A 100-token
	// cap alone is 200000 nano = 0.0002 USD.
	key, hash := h.createKey(0.0002, testExpiry)
	status, out := h.do("POST", "/v1/chat/completions", key, chatBody(testModel, "hi", false))
	if status != http.StatusPaymentRequired {
		t.Fatalf("status %d, want 402", status)
	}
	assertError(t, out, http.StatusPaymentRequired)
	if len(h.up.recorded()) != 0 {
		t.Fatal("upstream called despite 402")
	}
	if u, r, _ := h.usageNano(hash); u != 0 || r != 0 {
		t.Fatalf("402 left usage %d reserved %d", u, r)
	}
	// A smaller max_tokens fits.
	body := chatBody(testModel, "hi", false)
	body["max_tokens"] = 10
	if status, _ := h.do("POST", "/v1/chat/completions", key, body); status != http.StatusOK {
		t.Fatalf("small max_tokens: %d", status)
	}
}

func TestLimit402WhenAskedMaxTokensExceeds(t *testing.T) {
	h := newHarness(t, nil)
	// The forwarded cap (default_max_tokens) fits the limit, but the
	// max_tokens the client asked for does not: 402, as OpenRouter.
	key, hash := h.createKey(0.01, testExpiry)
	body := chatBody(testModel, "hi", false)
	body["max_tokens"] = 100_000_000
	status, out := h.do("POST", "/v1/chat/completions", key, body)
	if status != http.StatusPaymentRequired {
		t.Fatalf("status %d, want 402", status)
	}
	assertError(t, out, http.StatusPaymentRequired)
	if len(h.up.recorded()) != 0 {
		t.Fatal("upstream called despite 402")
	}
	if u, r, _ := h.usageNano(hash); u != 0 || r != 0 {
		t.Fatalf("402 left usage %d reserved %d", u, r)
	}
	// max_completion_tokens counts too; a coverable ask is still clamped.
	delete(body, "max_tokens")
	body["max_completion_tokens"] = 100_000_000
	if status, _ := h.do("POST", "/v1/chat/completions", key, body); status != http.StatusPaymentRequired {
		t.Fatalf("max_completion_tokens: %d, want 402", status)
	}
	delete(body, "max_completion_tokens")
	body["max_tokens"] = 1000
	if status, _ := h.do("POST", "/v1/chat/completions", key, body); status != http.StatusOK {
		t.Fatalf("coverable max_tokens: %d", status)
	}
}

func TestDisabledKeyAfterPatchRejected(t *testing.T) {
	h := newHarness(t, nil)
	key, hash := h.createKey(1, testExpiry)
	h.mgmt("PATCH", "/v1/keys/"+hash, map[string]any{"disabled": true})
	status, _ := h.do("POST", "/v1/chat/completions", key, chatBody(testModel, strings.Repeat("x", 10), false))
	if status != http.StatusUnauthorized {
		t.Fatalf("disabled: %d", status)
	}
}
