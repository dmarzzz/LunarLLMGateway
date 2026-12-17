package keyd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestConfigDefaultsAndResolve(t *testing.T) {
	c, err := ParseConfig([]byte(`{"state_dir":"/tmp/x","prices":{"m":{"input_usd_per_mtok":0.2,"output_usd_per_mtok":0.6}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != DefaultListen || c.UpstreamBase != DefaultUpstreamBase || c.DefaultMaxTokens != DefaultMaxTokens || !c.PublicModels() {
		t.Fatalf("defaults: %+v", c)
	}
	if err := c.Resolve(envMap(nil)); err == nil || !strings.Contains(err.Error(), "management key") {
		t.Fatalf("missing management key accepted: %v", err)
	}
	if err := c.Resolve(envMap(map[string]string{ManagementKeyEnv: "k"})); err != nil {
		t.Fatal(err)
	}
	if c.ManagementKey != "k" {
		t.Fatal("env key not used")
	}
	// The management key never appears in the JSON form of the config.
	out, _ := json.Marshal(c)
	if strings.Contains(string(out), `"k"`) {
		t.Fatal("management key serialized")
	}
}

func TestConfigManagementKeyFileAndUpstreamKey(t *testing.T) {
	dir := t.TempDir()
	kf := filepath.Join(dir, "mgmt")
	os.WriteFile(kf, []byte("from-file\n"), 0o600)
	c, err := ParseConfig([]byte(`{"state_dir":"s","management_key_file":"` + kf + `","upstream_key_env":"UP","upstream_base":"http://h:1/v1/","prices":{"m":{"input_usd_per_mtok":1,"output_usd_per_mtok":1}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Resolve(envMap(map[string]string{"UP": "upkey"})); err != nil {
		t.Fatal(err)
	}
	if c.ManagementKey != "from-file" || c.UpstreamKey != "upkey" || c.UpstreamBase != "http://h:1/v1" {
		t.Fatalf("resolved %+v", c)
	}
}

func TestConfigValidation(t *testing.T) {
	base := `"state_dir":"s","prices":{"m":{"input_usd_per_mtok":1,"output_usd_per_mtok":1}}`
	bad := map[string]string{
		"no prices":      `{"state_dir":"s"}`,
		"bad tier":       `{` + base + `,"tiers":{"m":4}}`,
		"zero tier":      `{` + base + `,"tiers":{"m":0}}`,
		"negative price": `{"state_dir":"s","prices":{"m":{"input_usd_per_mtok":-1}}}`,
		"no state dir":   `{"prices":{"m":{"input_usd_per_mtok":1}}}`,
		"bad upstream":   `{` + base + `,"upstream_base":"ftp://x"}`,
		"huge max":       `{` + base + `,"default_max_tokens":99999999}`,
		"spaced model":   `{"state_dir":"s","prices":{" m":{"input_usd_per_mtok":1}}}`,
	}
	for name, js := range bad {
		c, err := ParseConfig([]byte(js))
		if err == nil {
			err = c.Resolve(envMap(map[string]string{ManagementKeyEnv: "k"}))
		}
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := ParseConfig([]byte(`{` + base + `,"unknown_field":1}`)); err == nil {
		t.Error("unknown field accepted")
	}
	for _, tier := range []string{"1", "2", "3", "5", "8", "25", "100"} {
		c, _ := ParseConfig([]byte(`{` + base + `,"tiers":{"m":` + tier + `}}`))
		if err := c.Resolve(envMap(map[string]string{ManagementKeyEnv: "k"})); err != nil {
			t.Errorf("tier %s rejected: %v", tier, err)
		}
	}
}
