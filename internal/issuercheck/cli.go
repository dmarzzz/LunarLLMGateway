package issuercheck

import (
	"context"
	"flag"
	"fmt"
	"io"
	"time"
)

// ManagementKeyEnv names the environment variable that holds the issuer's
// management key. The key is never accepted on the command line.
const ManagementKeyEnv = "ISSUER_MANAGEMENT_KEY"

// Main is the issuer-check command. It returns the process exit code: 0 when
// every check that ran passed, 1 when one failed, 2 on a usage error.
func Main(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	var cfg Config
	fs := flag.NewFlagSet("issuer-check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&cfg.Base, "base", "", "management base URL without /v1, as given to serverd's --openrouter-api-base (required)")
	fs.StringVar(&cfg.InferenceBase, "inference-base", "", "level two: OpenAI base URL including /v1")
	fs.StringVar(&cfg.Model, "model", "", "level two: model id")
	fs.Float64Var(&cfg.InputUSDPerMTok, "input-usd-per-mtok", 0, "level two: the issuer's input price for the model")
	fs.Float64Var(&cfg.OutputUSDPerMTok, "output-usd-per-mtok", 0, "level two: the issuer's output price for the model")
	fs.IntVar(&cfg.MaxTokens, "max-tokens", 256, "level two: completion tokens asked per request")
	fs.IntVar(&cfg.Parallel, "parallel", 8, "level two: requests sent at once against one key")
	fs.DurationVar(&cfg.Grace, "grace", 5*time.Second, "level two: wait between disabling a key and reading its usage (serverd's settlement grace)")
	fs.DurationVar(&cfg.ExpiryLead, "expiry-lead", 5*time.Second, "level two: lifetime of the key used for the expiry check")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "usage: issuer-check --base URL [--inference-base URL --model ID --input-usd-per-mtok P --output-usd-per-mtok P]\n\n"+
			"Checks a key issuer against docs/ISSUER-CONTRACT.md. The management key comes\n"+
			"from $%s. Level one creates and deletes two keys. Level two runs when\n"+
			"--inference-base is given and level one passed; it creates three more keys and\n"+
			"sends paid requests to the model. Run it only against an issuer you operate.\n\n", ManagementKeyEnv)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg.ManagementKey = getenv(ManagementKeyEnv)
	levelTwo := cfg.InferenceBase != ""
	switch {
	case cfg.Base == "" || fs.NArg() != 0:
		fs.Usage()
		return 2
	case cfg.ManagementKey == "":
		fmt.Fprintf(stderr, "issuer-check: $%s is not set\n", ManagementKeyEnv)
		return 2
	case levelTwo && (cfg.Model == "" || cfg.InputUSDPerMTok < 0 || cfg.OutputUSDPerMTok <= 0 ||
		cfg.MaxTokens < 1 || cfg.Parallel < 3 || cfg.Grace < 0 || cfg.ExpiryLead < 2*time.Second):
		fmt.Fprintln(stderr, "issuer-check: level two needs --model, a positive --output-usd-per-mtok, --parallel of at least 3 and --expiry-lead of at least 2s")
		return 2
	}

	ctx := context.Background()
	fmt.Fprintf(stdout, "level one: management calls at %s\n", cfg.Base)
	failed := report(stdout, LevelOne(ctx, cfg))
	switch {
	case failed > 0:
		fmt.Fprintf(stdout, "level one: %d failed. Level two was not run.\n", failed)
		return 1
	case !levelTwo:
		fmt.Fprintln(stdout, "level one passed. Level two was not run (no --inference-base): nothing here shows that the limit holds, that usage is final after a disable, or that expiry is enforced.")
		return 0
	}
	fmt.Fprintf(stdout, "level two: paid requests to %s at %s\n", cfg.Model, cfg.InferenceBase)
	if failed = report(stdout, LevelTwo(ctx, cfg)); failed > 0 {
		fmt.Fprintf(stdout, "level two: %d failed.\n", failed)
		return 1
	}
	fmt.Fprintln(stdout, "level one and level two passed.")
	return 0
}

func report(w io.Writer, results []Result) (failed int) {
	for _, r := range results {
		mark := "ok  "
		if !r.OK {
			mark = "FAIL"
			failed++
		}
		fmt.Fprintf(w, "%s  %-26s %s\n", mark, r.Name, r.Detail)
	}
	return failed
}
