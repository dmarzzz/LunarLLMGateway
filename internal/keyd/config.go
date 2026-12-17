// Package keyd implements an OpenRouter-compatible key front end: the
// Management Keys API (/v1/keys) that zkAPI serverd's direct key mode calls,
// metered OpenAI-compatible inference (/v1/chat/completions, /v1/models)
// forwarded to a configured upstream, and the model-policy routes clientd
// reads (/chat/model-tickets, /chat/pinned-models).
package keyd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"sort"
	"strings"
)

// Defaults applied when the config file leaves a field unset.
const (
	DefaultListen       = "127.0.0.1:18710"
	DefaultUpstreamBase = "http://127.0.0.1:11434/v1"
	DefaultMaxTokens    = 1024

	// ManagementKeyEnv names the environment variable holding the management
	// bearer key. The key is never accepted on the command line.
	ManagementKeyEnv = "KEYD_MANAGEMENT_KEY"

	maxDefaultMaxTokens = 1_000_000
	maxPriceUSDPerMTok  = 10_000
)

// validTiers are the model-ticket tiers clientd maps to a request budget
// (zkapi-clientd internal/zkapi/model_budget.go:16-31). Any other tier blocks
// the model on the client, so keyd refuses to publish one.
var validTiers = map[uint64]bool{1: true, 2: true, 3: true, 5: true, 8: true, 25: true, 100: true}

// Price is a model's price in USD per million tokens.
type Price struct {
	InputUSDPerMTok  float64 `json:"input_usd_per_mtok"`
	OutputUSDPerMTok float64 `json:"output_usd_per_mtok"`
}

// Config is keyd's JSON configuration.
type Config struct {
	Listen            string            `json:"listen"`
	StateDir          string            `json:"state_dir"`
	UpstreamBase      string            `json:"upstream_base"`
	UpstreamKeyEnv    string            `json:"upstream_key_env"`
	DefaultMaxTokens  int64             `json:"default_max_tokens"`
	Prices            map[string]Price  `json:"prices"`
	Tiers             map[string]uint64 `json:"tiers"`
	DisabledModels    []string          `json:"disabled_models"`
	ModelsPublic      *bool             `json:"models_public"`
	ManagementKeyFile string            `json:"management_key_file"`

	// Resolved by Resolve; never read from the config file or argv.
	ManagementKey string `json:"-"`
	UpstreamKey   string `json:"-"`
}

// ParseConfig decodes a JSON config and applies defaults. Call Resolve
// afterwards (after any flag overrides) to load secrets and validate.
func ParseConfig(data []byte) (*Config, error) {
	var c Config
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	c.applyDefaults()
	return &c, nil
}

// LoadConfig reads and parses the config file at path.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return ParseConfig(data)
}

func (c *Config) applyDefaults() {
	if c.Listen == "" {
		c.Listen = DefaultListen
	}
	if c.UpstreamBase == "" {
		c.UpstreamBase = DefaultUpstreamBase
	}
	c.UpstreamBase = strings.TrimRight(c.UpstreamBase, "/")
	if c.DefaultMaxTokens == 0 {
		c.DefaultMaxTokens = DefaultMaxTokens
	}
	if c.ModelsPublic == nil {
		t := true
		c.ModelsPublic = &t
	}
	if c.DisabledModels == nil {
		c.DisabledModels = []string{}
	}
}

// PublicModels reports whether GET /v1/models is served without a key.
func (c *Config) PublicModels() bool { return c.ModelsPublic == nil || *c.ModelsPublic }

// Resolve loads the management key (env KEYD_MANAGEMENT_KEY, else
// management_key_file) and the optional upstream key (env named by
// upstream_key_env), then validates the whole config.
func (c *Config) Resolve(getenv func(string) string) error {
	c.applyDefaults()
	c.ManagementKey = getenv(ManagementKeyEnv)
	if c.ManagementKey == "" && c.ManagementKeyFile != "" {
		data, err := os.ReadFile(c.ManagementKeyFile)
		if err != nil {
			return fmt.Errorf("config: management_key_file: %w", err)
		}
		c.ManagementKey = strings.TrimSpace(string(data))
	}
	if c.UpstreamKeyEnv != "" {
		c.UpstreamKey = getenv(c.UpstreamKeyEnv)
	}
	return c.Validate()
}

// Validate checks the resolved config.
func (c *Config) Validate() error {
	if c.ManagementKey == "" {
		return errors.New("config: management key is empty (set " + ManagementKeyEnv + " or management_key_file)")
	}
	if c.StateDir == "" {
		return errors.New("config: state_dir is required")
	}
	u, err := url.Parse(c.UpstreamBase)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("config: upstream_base %q is not an http(s) URL", c.UpstreamBase)
	}
	if c.DefaultMaxTokens <= 0 || c.DefaultMaxTokens > maxDefaultMaxTokens {
		return fmt.Errorf("config: default_max_tokens must be in 1..%d", maxDefaultMaxTokens)
	}
	if len(c.Prices) == 0 {
		return errors.New("config: prices must list at least one model")
	}
	for model, p := range c.Prices {
		if model == "" || strings.TrimSpace(model) != model {
			return fmt.Errorf("config: invalid model id %q", model)
		}
		for _, v := range []float64{p.InputUSDPerMTok, p.OutputUSDPerMTok} {
			if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > maxPriceUSDPerMTok {
				return fmt.Errorf("config: price for %q must be in [0, %d] USD/Mtok", model, maxPriceUSDPerMTok)
			}
		}
	}
	for model, tier := range c.Tiers {
		if model == "" || strings.TrimSpace(model) != model {
			return fmt.Errorf("config: invalid tier model id %q", model)
		}
		if !validTiers[tier] {
			return fmt.Errorf("config: tier %d for %q is not one of 1,2,3,5,8,25,100", tier, model)
		}
	}
	for _, model := range c.DisabledModels {
		if model == "" || strings.TrimSpace(model) != model {
			return fmt.Errorf("config: invalid disabled model id %q", model)
		}
	}
	return nil
}

// modelTickets returns the published tier map. With no tiers configured,
// every priced model gets tier 1 so clientd always sees a non-empty map.
func (c *Config) modelTickets() map[string]uint64 {
	out := make(map[string]uint64)
	if len(c.Tiers) > 0 {
		for m, t := range c.Tiers {
			out[m] = t
		}
		return out
	}
	for m := range c.Prices {
		out[m] = 1
	}
	return out
}

// enabledModels returns the sorted priced models not in disabled_models.
func (c *Config) enabledModels() []string {
	disabled := c.disabledSet()
	models := make([]string, 0, len(c.Prices))
	for m := range c.Prices {
		if !disabled[m] {
			models = append(models, m)
		}
	}
	sort.Strings(models)
	return models
}

func (c *Config) disabledSet() map[string]bool {
	set := make(map[string]bool, len(c.DisabledModels))
	for _, m := range c.DisabledModels {
		set[m] = true
	}
	return set
}
