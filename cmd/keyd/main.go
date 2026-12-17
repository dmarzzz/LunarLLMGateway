// Command keyd serves OpenRouter-compatible key management and metered
// OpenAI-compatible inference over a configured upstream.
//
// The management key is read from the KEYD_MANAGEMENT_KEY environment
// variable or the config's management_key_file, never from argv.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/dmarzzz/LunarLLMGateway/internal/keyd"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "keyd:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("keyd", flag.ExitOnError)
	configPath := fs.String("config", "", "path to the JSON config file (required)")
	listen := fs.String("listen", "", "listen address (overrides config listen)")
	stateDir := fs.String("state-dir", "", "state directory (overrides config state_dir)")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "usage: keyd --config FILE [--listen ADDR] [--state-dir DIR]\n\n"+
			"The management key comes from $%s or the config's management_key_file.\n\n", keyd.ManagementKeyEnv)
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	if *configPath == "" {
		fs.Usage()
		return errors.New("--config is required")
	}
	cfg, err := keyd.LoadConfig(*configPath)
	if err != nil {
		return err
	}
	if *listen != "" {
		cfg.Listen = *listen
	}
	if *stateDir != "" {
		cfg.StateDir = *stateDir
	}
	if err := cfg.Resolve(os.Getenv); err != nil {
		return err
	}

	logger := keyd.NewLogger(os.Stderr)
	store, err := keyd.OpenStore(cfg.StateDir, logger)
	if err != nil {
		return err
	}
	srv := keyd.NewServer(cfg, store, logger)
	hs := srv.NewHTTPServer()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- hs.ListenAndServe() }()
	srv.LogStartup()

	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-ctx.Done():
	}
	srv.LogLifecycle("shutdown")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := hs.Shutdown(shutdownCtx); err != nil {
		_ = hs.Close()
	}
	return nil
}
