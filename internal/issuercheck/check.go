// Package issuercheck is a black-box check of the key-management contract
// that zkAPI's server expects from a key issuer (docs/ISSUER-CONTRACT.md). It
// speaks to the issuer over HTTP only, the way zkapi-serverd does, and
// applies the rules of crates/zkapi-serverd/src/openrouter.rs at the pinned
// zkAPI commit. Level one covers the five management calls. Level two sends
// paid inference and checks what the server cannot: that the limit holds,
// that usage is final after a key is disabled, and that expiry is enforced.
package issuercheck

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// mgmtTimeout is serverd's timeout for each management call
	// (openrouter.rs:66-68).
	mgmtTimeout = 30 * time.Second
	// maxListedKeys is where serverd stops paging the key list
	// (openrouter.rs:355-359).
	maxListedKeys = 10_000
	// leaseTTL is the key lifetime serverd asks for by default
	// (zkapi-cli main.rs --openrouter-lease-ttl-seconds).
	leaseTTL = 300 * time.Second
	// templateTokens is the allowance for tokens a chat template adds.
	templateTokens = 64
	chatTimeout    = 2 * time.Minute
	streamWait     = 30 * time.Second
	prompt         = "Count upward from 1, one number per line, and do not stop."
)

// Config says what to check.
type Config struct {
	// Base is the management base URL without /v1, the value serverd takes as
	// --openrouter-api-base.
	Base          string
	ManagementKey string

	// Level two only. InferenceBase includes /v1. The prices are the ones the
	// issuer charges for Model.
	InferenceBase    string
	Model            string
	InputUSDPerMTok  float64
	OutputUSDPerMTok float64
	MaxTokens        int           // completion tokens asked per request
	Parallel         int           // requests sent at once against one key
	Grace            time.Duration // wait between disabling a key and reading its usage
	ExpiryLead       time.Duration // lifetime of the key used for the expiry check
}

// Result is the outcome of one named check.
type Result struct {
	Name   string
	OK     bool
	Detail string
}

type checker struct {
	cfg  Config
	mgmt *http.Client
	chat *http.Client
	out  []Result
	live map[string]bool // hashes of keys created and not yet deleted
}

func newChecker(cfg Config) *checker {
	cfg.Base = strings.TrimRight(cfg.Base, "/")
	cfg.InferenceBase = strings.TrimRight(cfg.InferenceBase, "/")
	return &checker{
		cfg:  cfg,
		mgmt: &http.Client{Timeout: mgmtTimeout},
		chat: &http.Client{},
		live: map[string]bool{},
	}
}

// LevelOne exercises the five management calls and the echoes serverd checks.
// It creates two keys and deletes them.
func LevelOne(ctx context.Context, cfg Config) []Result {
	c := newChecker(cfg)
	defer c.cleanup()
	c.levelOne(ctx)
	return c.out
}

// LevelTwo sends inference through keys it creates and checks the limit,
// the finality of usage after a disable, and expiry.
func LevelTwo(ctx context.Context, cfg Config) []Result {
	c := newChecker(cfg)
	defer c.cleanup()
	c.levelTwo(ctx)
	return c.out
}

func (c *checker) run(name string, check func() (string, error)) bool {
	detail, err := check()
	if err != nil {
		detail = err.Error()
	}
	c.out = append(c.out, Result{Name: name, OK: err == nil, Detail: detail})
	return err == nil
}

// cleanup deletes whatever the checks left behind.
func (c *checker) cleanup() {
	ctx, cancel := context.WithTimeout(context.Background(), mgmtTimeout)
	defer cancel()
	for hash := range c.live {
		_, _ = c.deleteKey(ctx, hash)
	}
}

func newName() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "issuer-check-" + hex.EncodeToString(b[:])
}

// expiryString formats a time as serverd does (openrouter.rs:367-382).
func expiryString(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05Z")
}

// expiryMatches is openrouter_expiry_matches (openrouter.rs:387-394).
func expiryMatches(actual, expected string) bool {
	if actual == expected {
		return true
	}
	prefix, ok := strings.CutSuffix(expected, "Z")
	return ok && actual == prefix+".000Z"
}

// limitMatches is the limit comparison at openrouter.rs:134-137.
func limitMatches(actual, requested float64) bool {
	return math.Abs(actual-requested) <= math.Max(2.220446049250313e-16, requested*1e-9)
}

func success(status int) bool { return status >= 200 && status <= 299 }

func truncate(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}

// call sends one management request. bearer is sent as given, so that the
// auth check can send a wrong one or none.
func (c *checker) call(ctx context.Context, bearer, method, path string, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.Base+path, rd)
	if err != nil {
		return 0, nil, err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.mgmt.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	return resp.StatusCode, raw, err
}

// keyData holds the fields of a key object that serverd reads
// (openrouter.rs:44-62). Pointers tell an absent or null field from a zero
// where serverd accepts both; UnmarshalJSON refuses a null where it does not.
type keyData struct {
	Hash        string   `json:"hash"`
	Name        string   `json:"name"`
	Limit       *float64 `json:"limit"`
	ExpiresAt   *string  `json:"expires_at"`
	IncludeBYOK bool     `json:"include_byok_in_limit"`
	Usage       *float64 `json:"usage"`
	BYOKUsage   *float64 `json:"byok_usage"`
	Disabled    bool     `json:"disabled"`
}

// nullField is an explicit JSON null in a field of a key object that serverd
// declares as a plain string or bool.
type nullField string

func (f nullField) Error() string {
	return fmt.Sprintf("the %q of a key object is null; serverd takes a missing field as empty or false, and fails the whole response on a null", string(f))
}

// UnmarshalJSON refuses the nulls that serverd's parser refuses. Its
// #[serde(default)] covers a field that is missing, not one that is null, and
// only usage, byok_usage, limit and expires_at are declared as Option
// (openrouter.rs:44-62).
func (d *keyData) UnmarshalJSON(raw []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	for _, f := range []string{"hash", "name", "include_byok_in_limit", "disabled"} {
		if string(fields[f]) == "null" {
			return nullField(f)
		}
	}
	type plain keyData
	return json.Unmarshal(raw, (*plain)(d))
}

// shapeError reports a null that serverd refuses as such, and anything else
// as a response of the wrong shape.
func shapeError(err error, shape string) error {
	var null nullField
	if errors.As(err, &null) {
		return null
	}
	return errors.New(shape)
}

// createKey is create_key (openrouter.rs:91-154). The plaintext key never
// appears in an error.
func (c *checker) createKey(ctx context.Context, name string, limit float64, expires time.Time) (key, hash string, took time.Duration, err error) {
	want := expiryString(expires)
	start := time.Now()
	status, raw, err := c.call(ctx, c.cfg.ManagementKey, http.MethodPost, "/v1/keys", map[string]any{
		"name": name, "limit": limit, "expires_at": want, "include_byok_in_limit": true,
	})
	took = time.Since(start)
	if err != nil {
		return "", "", took, err
	}
	if !success(status) {
		return "", "", took, fmt.Errorf("create returned %d: %s", status, truncate(raw))
	}
	var env struct {
		Key  *string  `json:"key"`
		Data *keyData `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.Key == nil || env.Data == nil {
		return "", "", took, shapeError(err, `create response is not {"key": "...", "data": {...}}`)
	}
	d := env.Data
	if d.Hash != "" {
		c.live[d.Hash] = true
	}
	if *env.Key == "" || d.Hash == "" {
		return "", "", took, errors.New("create response has an empty key or data.hash")
	}
	var wrong []string
	if d.Limit == nil || !limitMatches(*d.Limit, limit) {
		wrong = append(wrong, fmt.Sprintf("data.limit is not the requested %v", limit))
	}
	if d.ExpiresAt == nil || !expiryMatches(*d.ExpiresAt, want) {
		wrong = append(wrong, fmt.Sprintf("data.expires_at is not %q or the same with .000Z", want))
	}
	if !d.IncludeBYOK {
		wrong = append(wrong, "data.include_byok_in_limit is not true")
	}
	if len(wrong) > 0 {
		// serverd deletes the key and fails the lease (openrouter.rs:143-149).
		_, _ = c.deleteKey(ctx, d.Hash)
		return "", "", took, errors.New(strings.Join(wrong, "; "))
	}
	return *env.Key, d.Hash, took, nil
}

// keyUsage is get_key_usage (openrouter.rs:156-203).
func (c *checker) keyUsage(ctx context.Context, hash string) (usd float64, disabled bool, err error) {
	status, raw, err := c.call(ctx, c.cfg.ManagementKey, http.MethodGet, "/v1/keys/"+hash, nil)
	if err != nil {
		return 0, false, err
	}
	if !success(status) {
		return 0, false, fmt.Errorf("usage read returned %d: %s", status, truncate(raw))
	}
	var env struct {
		Data *keyData `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.Data == nil {
		return 0, false, shapeError(err, `usage response is not {"data": {...}}`)
	}
	d := env.Data
	if d.Usage == nil || d.BYOKUsage == nil || *d.Usage < 0 || *d.BYOKUsage < 0 {
		return 0, false, errors.New("data.usage and data.byok_usage must both be present and not negative")
	}
	return *d.Usage + *d.BYOKUsage, d.Disabled, nil
}

// disableKey is disable_key (openrouter.rs:206-236).
func (c *checker) disableKey(ctx context.Context, hash string) error {
	status, raw, err := c.call(ctx, c.cfg.ManagementKey, http.MethodPatch, "/v1/keys/"+hash, map[string]any{"disabled": true})
	if err != nil {
		return err
	}
	if !success(status) {
		return fmt.Errorf("disable returned %d: %s", status, truncate(raw))
	}
	var env struct {
		Data *keyData `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.Data == nil {
		return shapeError(err, `disable response is not {"data": {...}}`)
	}
	if !env.Data.Disabled {
		return errors.New("disable response does not carry data.disabled true")
	}
	return nil
}

// deleteKey is delete_key (openrouter.rs:238-268): a 404 counts as done, and
// a success other than 204 must carry {"deleted": true}.
func (c *checker) deleteKey(ctx context.Context, hash string) (status int, err error) {
	status, raw, err := c.call(ctx, c.cfg.ManagementKey, http.MethodDelete, "/v1/keys/"+hash, nil)
	if err != nil {
		return 0, err
	}
	switch {
	case status == http.StatusNotFound:
	case !success(status):
		return status, fmt.Errorf("delete returned %d: %s", status, truncate(raw))
	case status != http.StatusNoContent:
		var body struct {
			Deleted any `json:"deleted"`
		}
		if json.Unmarshal(raw, &body) != nil || body.Deleted != true {
			return status, fmt.Errorf(`delete returned %d without {"deleted": true}`, status)
		}
	}
	delete(c.live, hash)
	return status, nil
}

// hashesNamed is key_hashes_named (openrouter.rs:317-362): add the length of
// each page to the offset until a page is empty.
func (c *checker) hashesNamed(ctx context.Context, name string) (hashes []string, pages int, err error) {
	for offset := 0; ; pages++ {
		status, raw, err := c.call(ctx, c.cfg.ManagementKey, http.MethodGet, fmt.Sprintf("/v1/keys?offset=%d", offset), nil)
		if err != nil {
			return nil, pages, err
		}
		if !success(status) {
			return nil, pages, fmt.Errorf("list returned %d: %s", status, truncate(raw))
		}
		var env struct {
			Data json.RawMessage `json:"data"`
		}
		var page []keyData
		if json.Unmarshal(raw, &env) != nil || len(env.Data) == 0 || env.Data[0] != '[' {
			return nil, pages, errors.New(`list response is not {"data": [...]}`)
		}
		if err := json.Unmarshal(env.Data, &page); err != nil {
			return nil, pages, shapeError(err, `list response is not {"data": [...]}`)
		}
		if len(page) == 0 {
			return hashes, pages + 1, nil
		}
		offset += len(page)
		for _, k := range page {
			if k.Name == name && k.Hash != "" {
				hashes = append(hashes, k.Hash)
			}
		}
		if offset > maxListedKeys {
			return nil, pages, fmt.Errorf("no empty page after %d keys; serverd stops here and fails the lease retry", maxListedKeys)
		}
	}
}

func (c *checker) levelOne(ctx context.Context) {
	c.run("auth", func() (string, error) { return c.checkAuth(ctx) })

	name := newName()
	var hash string
	if !c.run("create", func() (string, error) {
		_, h, took, err := c.createKey(ctx, name, 1.234567, time.Now().Add(leaseTTL))
		hash = h
		return fmt.Sprintf("key, hash, limit, expires_at and include_byok_in_limit came back as required, in %s", took.Round(time.Millisecond)), err
	}) {
		return
	}
	c.run("get", func() (string, error) {
		usd, disabled, err := c.keyUsage(ctx, hash)
		switch {
		case err != nil:
			return "", err
		case usd != 0:
			return "", fmt.Errorf("a key that was never used reports usage %v", usd)
		case disabled:
			return "", errors.New("a new key reports disabled true")
		}
		return "usage and byok_usage present, zero on a new key", nil
	})
	c.run("list", func() (string, error) {
		hashes, pages, err := c.hashesNamed(ctx, name)
		if err != nil {
			return "", err
		}
		if len(hashes) != 1 || hashes[0] != hash {
			return "", fmt.Errorf("paging by offset found %d keys with the new key's name, want exactly the new key", len(hashes))
		}
		return fmt.Sprintf("found the key by name; the listing ended with an empty page after %d pages", pages), nil
	})
	c.run("disable", func() (string, error) {
		return "response carries data.disabled true", c.disableKey(ctx, hash)
	})
	c.run("get-disabled", func() (string, error) {
		_, disabled, err := c.keyUsage(ctx, hash)
		if err == nil && !disabled {
			err = errors.New("usage read after disable reports disabled false; serverd would not settle from it")
		}
		return "usage read after disable reports disabled true", err
	})
	c.run("delete", func() (string, error) {
		status, err := c.deleteKey(ctx, hash)
		if err == nil && status == http.StatusNotFound {
			err = errors.New("delete of an existing key returned 404")
		}
		return fmt.Sprintf("returned %d with the confirmation serverd requires", status), err
	})
	c.run("delete-again", func() (string, error) {
		status, err := c.deleteKey(ctx, hash)
		return fmt.Sprintf("a repeated delete returned %d, which serverd accepts", status), err
	})
	c.run("retire-deleted", func() (string, error) {
		// retire_key (openrouter.rs:283-306): the background cleanup of a
		// key that is already gone must be able to finish.
		status, raw, err := c.call(ctx, c.cfg.ManagementKey, http.MethodPatch, "/v1/keys/"+hash, map[string]any{"disabled": true})
		switch {
		case err != nil:
			return "", err
		case status == http.StatusNotFound:
			return "disable of a deleted key returned 404, which ends the cleanup", nil
		case !success(status):
			return "", fmt.Errorf("disable of a deleted key returned %d, so serverd would retry the cleanup without end: %s", status, truncate(raw))
		}
		_, err = c.deleteKey(ctx, hash)
		return fmt.Sprintf("disable of a deleted key returned %d and the delete after it was accepted", status), err
	})
	c.run("delete-enabled", func() (string, error) {
		// serverd deletes a key it never disabled when an echo is wrong or
		// the lease cannot be activated (openrouter.rs:145, processor_v2.rs:1517).
		_, h, _, err := c.createKey(ctx, newName(), 1, time.Now().Add(leaseTTL))
		if err != nil {
			return "", err
		}
		status, err := c.deleteKey(ctx, h)
		if err == nil && status == http.StatusNotFound {
			err = errors.New("delete of an existing key returned 404")
		}
		return "a key that was never disabled can be deleted", err
	})
}

// checkAuth requires that the management calls refuse a missing and a wrong
// bearer. serverd does not test this; the issuer's safety depends on it.
func (c *checker) checkAuth(ctx context.Context) (string, error) {
	for _, bearer := range []string{"", "issuer-check-not-the-management-key"} {
		label := "a wrong bearer"
		if bearer == "" {
			label = "no bearer"
		}
		status, _, err := c.call(ctx, bearer, http.MethodGet, "/v1/keys", nil)
		if err != nil {
			return "", err
		}
		if success(status) {
			return "", fmt.Errorf("the key list answered %d to %s", status, label)
		}
		status, raw, err := c.call(ctx, bearer, http.MethodPost, "/v1/keys", map[string]any{
			"name": newName(), "limit": 1, "expires_at": expiryString(time.Now().Add(leaseTTL)), "include_byok_in_limit": true,
		})
		if err != nil {
			return "", err
		}
		if success(status) {
			var env struct {
				Data keyData `json:"data"`
			}
			if json.Unmarshal(raw, &env) == nil && env.Data.Hash != "" {
				_, _ = c.deleteKey(ctx, env.Data.Hash)
			}
			return "", fmt.Errorf("key creation answered %d to %s", status, label)
		}
	}
	return "list and create refuse a missing and a wrong bearer", nil
}

// chatBody is the request level two sends.
func (c *checker) chatBody(maxTokens int, stream bool) []byte {
	body, _ := json.Marshal(map[string]any{
		"model":      c.cfg.Model,
		"max_tokens": maxTokens,
		"stream":     stream,
		"messages":   []any{map[string]any{"role": "user", "content": prompt}},
	})
	return body
}

func (c *checker) chatDo(ctx context.Context, key string, maxTokens int, stream bool) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.InferenceBase+"/chat/completions", bytes.NewReader(c.chatBody(maxTokens, stream)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	return c.chat.Do(req)
}

// chatStatus sends one short request and returns only its status.
func (c *checker) chatStatus(ctx context.Context, key string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, chatTimeout)
	defer cancel()
	resp, err := c.chatDo(ctx, key, 1, false)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 16<<20))
	return resp.StatusCode, nil
}

// cost prices token counts with the configured prices, in USD.
func (c *checker) cost(promptTokens, completionTokens int64) float64 {
	return (float64(promptTokens)*c.cfg.InputUSDPerMTok + float64(completionTokens)*c.cfg.OutputUSDPerMTok) / 1e6
}

// twoRequestLimit is a limit that covers two requests and not three: twice
// the ceiling of one request (every body byte counted as a prompt token, the
// template allowance, and the full completion), rounded up to the whole
// micro-dollars serverd sends.
func (c *checker) twoRequestLimit() float64 {
	body := int64(len(c.chatBody(c.cfg.MaxTokens, false)))
	ceiling := c.cost(body+templateTokens, int64(c.cfg.MaxTokens))
	return math.Max(math.Ceil(2*ceiling*1e6), 1) / 1e6
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

func above(value, limit float64) bool { return value > limit*(1+1e-9) }

func (c *checker) levelTwo(ctx context.Context) {
	limit := c.twoRequestLimit()
	c.run("cap-parallel", func() (string, error) { return c.checkCap(ctx, limit) })
	c.checkDisable(ctx, limit)
	c.run("expired-key-refused", func() (string, error) { return c.checkExpiry(ctx, limit) })
}

// checkCap sends Parallel requests at once against a key whose limit covers
// two of them, then reads usage the way settlement does.
func (c *checker) checkCap(ctx context.Context, limit float64) (string, error) {
	key, hash, _, err := c.createKey(ctx, newName(), limit, time.Now().Add(leaseTTL))
	if err != nil {
		return "", err
	}
	defer c.deleteKey(ctx, hash)

	type outcome struct {
		status             int
		prompt, completion int64
		metered            bool
		err                error
	}
	outcomes := make([]outcome, c.cfg.Parallel)
	var wg sync.WaitGroup
	for i := range outcomes {
		wg.Add(1)
		go func(o *outcome) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(ctx, chatTimeout)
			defer cancel()
			resp, err := c.chatDo(ctx, key, c.cfg.MaxTokens, false)
			if err != nil {
				o.err = err
				return
			}
			defer resp.Body.Close()
			raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
			if err != nil {
				o.err = err
				return
			}
			o.status = resp.StatusCode
			var doc struct {
				Usage *struct {
					Prompt     *int64 `json:"prompt_tokens"`
					Completion *int64 `json:"completion_tokens"`
				} `json:"usage"`
			}
			if success(o.status) && json.Unmarshal(raw, &doc) == nil && doc.Usage != nil && doc.Usage.Prompt != nil && doc.Usage.Completion != nil {
				o.prompt, o.completion, o.metered = *doc.Usage.Prompt, *doc.Usage.Completion, true
			}
		}(&outcomes[i])
	}
	wg.Wait()

	served, refused, unmetered := 0, 0, 0
	var worth float64
	statuses := map[int]int{}
	for _, o := range outcomes {
		if o.err != nil {
			return "", fmt.Errorf("a request failed in transport: %v", o.err)
		}
		statuses[o.status]++
		if !success(o.status) {
			refused++
			continue
		}
		served++
		if o.metered {
			worth += c.cost(o.prompt, o.completion)
		} else {
			unmetered++
		}
	}
	if err := c.disableKey(ctx, hash); err != nil {
		return "", err
	}
	sleep(ctx, c.cfg.Grace)
	reported, _, err := c.keyUsage(ctx, hash)
	if err != nil {
		return "", err
	}
	summary := fmt.Sprintf("%d of %d parallel requests served (statuses %s); limit %.6f USD, tokens served worth %.6f USD, issuer reports %.6f USD",
		served, len(outcomes), statusCounts(statuses), limit, worth, reported)
	if unmetered > 0 {
		summary += fmt.Sprintf("; %d served responses carried no token usage, so their worth is not counted", unmetered)
	}
	switch {
	case served == 0:
		return "", errors.New("no request was served, so the limit was not tested: " + summary)
	case above(worth, limit):
		return "", errors.New("overspend, the tokens served are worth more than the limit: " + summary)
	case above(reported, limit):
		return "", errors.New("overspend, the issuer reports usage above the limit, which serverd clamps at the operator's cost: " + summary)
	case reported <= 0:
		return "", errors.New("requests were served and the issuer reports no usage: " + summary)
	case refused == 0:
		return "", errors.New("inconclusive, every request fit inside the limit so the limit was never reached (raise --max-tokens): " + summary)
	}
	return summary, nil
}

func statusCounts(statuses map[int]int) string {
	codes := make([]int, 0, len(statuses))
	for code := range statuses {
		codes = append(codes, code)
	}
	sort.Ints(codes)
	parts := make([]string, 0, len(codes))
	for _, code := range codes {
		parts = append(parts, fmt.Sprintf("%dx%d", statuses[code], code))
	}
	return strings.Join(parts, " ")
}

// checkDisable disables a key while a stream is in flight, reads usage after
// the grace as settlement does, and reads it again once the stream is over.
// It records two results.
func (c *checker) checkDisable(ctx context.Context, limit float64) {
	var refusal error
	refusalDetail := "not reached"
	c.run("usage-final-after-disable", func() (string, error) {
		refusal = errors.New("not run: the check before it stopped early")
		key, hash, _, err := c.createKey(ctx, newName(), limit, time.Now().Add(leaseTTL))
		if err != nil {
			return "", err
		}
		defer c.deleteKey(ctx, hash)

		streamCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		// A stream that never sends anything must not hang the check.
		defer time.AfterFunc(chatTimeout, cancel).Stop()
		resp, err := c.chatDo(streamCtx, key, c.cfg.MaxTokens, true)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if !success(resp.StatusCode) {
			return "", fmt.Errorf("the streamed request returned %d", resp.StatusCode)
		}
		br := bufio.NewReader(resp.Body)
		for {
			line, err := br.ReadString('\n')
			if strings.TrimSpace(line) != "" {
				break
			}
			if err != nil {
				return "", errors.New("the stream ended before it sent anything")
			}
		}
		ended := make(chan struct{})
		go func() {
			_, _ = io.Copy(io.Discard, br)
			close(ended)
		}()
		select {
		case <-ended:
			return "", errors.New("inconclusive, the stream ended before the key was disabled (raise --max-tokens)")
		default:
		}
		if err := c.disableKey(ctx, hash); err != nil {
			return "", err
		}
		sleep(ctx, c.cfg.Grace)
		atRead, disabled, err := c.keyUsage(ctx, hash)
		if err != nil {
			return "", err
		}
		if !disabled {
			return "", errors.New("usage read after disable reports disabled false")
		}

		status, err := c.chatStatus(ctx, key)
		switch {
		case err != nil:
			refusal = err
		case success(status):
			refusal = fmt.Errorf("a request with the disabled key was served with %d", status)
		default:
			refusal, refusalDetail = nil, fmt.Sprintf("a request with the disabled key returned %d", status)
		}

		how := "the issuer ended the stream"
		select {
		case <-ended:
		case <-time.After(streamWait):
			how = fmt.Sprintf("the stream was still open %s after the disable and the check closed it", streamWait)
			cancel()
			<-ended
		}
		sleep(ctx, c.cfg.Grace)
		after, _, err := c.keyUsage(ctx, hash)
		if err != nil {
			return "", err
		}
		if math.Abs(after-atRead) > 1e-12 {
			return "", fmt.Errorf("usage was %.9f USD at the read serverd settles on and %.9f USD after the stream was over (%s)", atRead, after, how)
		}
		return fmt.Sprintf("usage was %.9f USD %s after the disable and the same after the stream was over (%s)", atRead, c.cfg.Grace, how), nil
	})
	c.run("disabled-key-refused", func() (string, error) { return refusalDetail, refusal })
}

// checkExpiry waits for a short-lived key to expire and requires a refusal.
func (c *checker) checkExpiry(ctx context.Context, limit float64) (string, error) {
	expires := time.Now().Truncate(time.Second).Add(c.cfg.ExpiryLead)
	key, hash, _, err := c.createKey(ctx, newName(), limit, expires)
	if err != nil {
		return "", err
	}
	defer c.deleteKey(ctx, hash)
	sleep(ctx, time.Until(expires)+time.Second)
	status, err := c.chatStatus(ctx, key)
	if err != nil {
		return "", err
	}
	late := time.Since(expires).Round(100 * time.Millisecond)
	if success(status) {
		return "", fmt.Errorf("a request %s after expires_at was served with %d", late, status)
	}
	return fmt.Sprintf("a request %s after expires_at returned %d", late, status), nil
}
