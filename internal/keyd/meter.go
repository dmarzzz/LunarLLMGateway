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

// reservation is one in-flight request's claim on its key's limit. It is
// settled exactly once: by the request when it ends, or by the store when the
// key is disabled, deleted or expires first. Fields are guarded by store.mu.
type reservation struct {
	store   *Store
	key     *Key
	worst   int64
	charge  int64 // what settling charges; the worst case until usage is known
	settled bool
	expiry  *time.Timer
	cancel  func() // stops the request; called without store.mu
}

// reserve sets aside worst nano-USD against the key's remaining limit. It
// re-checks the key under the store lock, so a key disabled, deleted or
// expired since authentication is refused.
func (s *Store) reserve(hash string, worst int64, now time.Time) (*reservation, error) {
	return s.reserveCovering(hash, worst, worst, now, func() {})
}

// reserveCovering is reserve that also refuses unless the remaining limit
// covers need (>= worst), the cost of what the client asked for. cancel is
// called if the key is disabled, deleted or expires before the reservation is
// settled; by then the store has settled it.
func (s *Store) reserveCovering(hash string, worst, need int64, now time.Time, cancel func()) (*reservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := s.keys[hash]
	if k == nil || !k.usable(now) {
		return nil, errUnauthorized
	}
	if worst < 0 || max(worst, need) > k.LimitNano-k.UsageNano-k.ReservedNano {
		return nil, errLimit
	}
	k.ReservedNano += worst
	r := &reservation{store: s, key: k, worst: worst, charge: worst, cancel: cancel}
	if s.inflight[hash] == nil {
		s.inflight[hash] = make(map[*reservation]struct{})
	}
	s.inflight[hash][r] = struct{}{}
	r.expiry = time.AfterFunc(k.ExpiresAt.Sub(now), r.expire)
	return r, nil
}

// setCharge records the request's actual cost, clamped to the reservation. It
// returns the amount charged, which no longer changes once settled.
func (r *reservation) setCharge(actual int64) int64 {
	r.store.mu.Lock()
	defer r.store.mu.Unlock()
	if !r.settled {
		r.charge = min(max(actual, 0), r.worst)
	}
	return r.charge
}

// settle releases the reservation and charges the key, unless the store did
// so already, and persists when usage changed. It returns the charge.
func (r *reservation) settle() int64 {
	r.store.mu.Lock()
	settledNow := r.settleLocked()
	charge := r.charge
	r.store.mu.Unlock()
	if settledNow && charge > 0 {
		if err := r.store.persist(); err != nil {
			r.store.log.persistFailed(err)
		}
	}
	return charge
}

// settleLocked moves the charge from reserved to used. It reports false if
// the reservation was already settled. store.mu must be held.
func (r *reservation) settleLocked() bool {
	if r.settled {
		return false
	}
	r.settled = true
	r.expiry.Stop()
	r.key.ReservedNano -= r.worst
	r.key.UsageNano += r.charge
	set := r.store.inflight[r.key.Hash]
	delete(set, r)
	if len(set) == 0 {
		delete(r.store.inflight, r.key.Hash)
	}
	return true
}

// expire settles and stops the request when its key expires.
func (r *reservation) expire() {
	r.settle()
	r.cancel()
}

// retireLocked settles every in-flight reservation of a key that is no longer
// usable, so its reported usage is final, and returns a function that stops
// those requests. store.mu must be held; call the result after releasing it.
func (s *Store) retireLocked(hash string) (stop func()) {
	var cancels []func()
	for r := range s.inflight[hash] {
		r.settleLocked()
		cancels = append(cancels, r.cancel)
	}
	return func() {
		for _, cancel := range cancels {
			cancel()
		}
	}
}
