package keyd

import (
	"math"
	"time"
)

// promptOverheadTokens covers tokens a chat template adds that are not in
// the request body (role markers, a default system prompt).
const promptOverheadTokens = 64

// nanoPerUSD converts USD to the nano-USD units all accounting uses.
const nanoPerUSD = 1e9

// rate is a model price in pico-USD per token. 1 USD/Mtok = 1e6 pico-USD per
// token, so any price ≥ 1e-6 USD/Mtok is represented without loss.
type rate struct {
	inPico, outPico int64
}

func newRate(p Price) rate {
	return rate{inPico: picoPerToken(p.InputUSDPerMTok), outPico: picoPerToken(p.OutputUSDPerMTok)}
}

func picoPerToken(usdPerMTok float64) int64 {
	if usdPerMTok <= 0 {
		return 0
	}
	v := int64(math.Round(usdPerMTok * 1e6))
	if v == 0 {
		v = 1 // never round a non-zero price down to free
	}
	return v
}

// cost returns the price of the given token counts in nano-USD, rounded up.
func (r rate) cost(inTokens, outTokens int64) int64 {
	pico := addSat(mulSat(max(inTokens, 0), r.inPico), mulSat(max(outTokens, 0), r.outPico))
	if pico == math.MaxInt64 {
		return math.MaxInt64
	}
	return (pico + 999) / 1000
}

func mulSat(a, b int64) int64 {
	if a == 0 || b == 0 {
		return 0
	}
	if a > math.MaxInt64/b {
		return math.MaxInt64
	}
	return a * b
}

func addSat(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// capTokens is the completion-token cap forwarded upstream: the smallest of
// the client's max_tokens / max_completion_tokens and default_max_tokens.
func capTokens(requested []int64, defaultMax int64) int64 {
	c := defaultMax
	for _, v := range requested {
		if v > 0 && v < c {
			c = v
		}
	}
	return c
}

// worstCase bounds a request's cost: every body byte counted as a prompt
// token (plus template overhead), and the full completion cap.
func (r rate) worstCase(bodyBytes int, capTok int64) int64 {
	return r.cost(int64(bodyBytes)+promptOverheadTokens, capTok)
}

// limitNano converts a USD limit to nano-USD, rounding down. A product within
// a few ulps of an integer is taken as that integer, so a limit such as 1e-6
// is not lost to binary representation error (1e-6*1e9 = 999.9999999999999).
func limitNano(limitUSD float64) int64 {
	v := limitUSD * nanoPerUSD
	if r := math.Round(v); math.Abs(v-r) <= 4*math.Abs(v)*0x1p-52 {
		return int64(r)
	}
	return int64(math.Floor(v))
}

// usd converts nano-USD to USD.
func usd(nano int64) float64 { return float64(nano) / nanoPerUSD }

// reserve sets aside worst nano-USD against the key's remaining limit. It
// re-checks the key under the store lock, so a key disabled, deleted or
// expired since authentication is refused.
func (s *Store) reserve(hash string, worst int64, now time.Time) error {
	return s.reserveCovering(hash, worst, worst, now)
}

// reserveCovering is reserve that also refuses unless the remaining limit
// covers need (>= worst), the cost of what the client asked for.
func (s *Store) reserveCovering(hash string, worst, need int64, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := s.keys[hash]
	if k == nil || !k.usable(now) {
		return errUnauthorized
	}
	if worst < 0 || max(worst, need) > k.LimitNano-k.UsageNano-k.ReservedNano {
		return errLimit
	}
	k.ReservedNano += worst
	return nil
}

// settle releases a reservation and charges the actual cost, clamped to the
// reservation. It applies even to keys disabled or deleted since the
// reservation, and persists when usage changed. It returns the charge.
func (s *Store) settle(hash string, reserved, actual int64) int64 {
	charge := min(max(actual, 0), reserved)
	s.mu.Lock()
	k := s.keys[hash]
	if k == nil {
		s.mu.Unlock()
		return 0
	}
	k.ReservedNano -= reserved
	if k.ReservedNano < 0 {
		k.ReservedNano = 0
	}
	k.UsageNano += charge
	s.mu.Unlock()
	if charge > 0 {
		if err := s.persist(); err != nil {
			s.log.persistFailed(err)
		}
	}
	return charge
}
