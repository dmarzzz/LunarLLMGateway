// Command attest serves GET /attestation?nonce=<hex>: evidence binding the
// gateway's manifest hash and endpoint key (TLS SPKI or onion key) to a fresh
// nonce, signed by a TEE quote (dstack backend) or by a local key (mock
// backend, for hosts without a TEE; clearly labelled as such).
//
//	attest --backend mock --manifest lunar.json --tls-cert run/ca/gateway.pem
//	attest --backend dstack --manifest lunar.json --onion-pubkey /var/lib/tor/hs/hs_ed25519_public_key
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/dmarzzz/LunarLLMGateway/internal/attest"
)

const defaultListen = "127.0.0.1:18710"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		fmt.Fprintln(os.Stderr, "attest:", err)
		os.Exit(2)
	}
}

type config struct {
	listen  string
	handler http.Handler
}

func defaultMockKey() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join("run", "attest", "mock_ed25519.key")
	}
	return filepath.Join(home, "LunarLLMGateway", "run", "attest", "mock_ed25519.key")
}

// setup parses flags, loads keys and builds the handler.
func setup(args []string, stdout io.Writer) (*config, error) {
	fs := flag.NewFlagSet("attest", flag.ContinueOnError)
	fs.SetOutput(stdout)
	listen := fs.String("listen", defaultListen, "listen address (plain HTTP; TLS belongs to the gateway edge)")
	backend := fs.String("backend", attest.BackendMock, "attestation backend: mock|dstack")
	manifest := fs.String("manifest", "", "deployment manifest file whose sha256 is bound (required)")
	tlsCert := fs.String("tls-cert", "", "PEM certificate of the TLS endpoint; its SPKI sha256 is bound")
	onion := fs.String("onion-pubkey", "", "onion service public key (32 raw bytes or Tor hs_ed25519_public_key); its sha256 is bound")
	mockKey := fs.String("mock-key", defaultMockKey(), "mock backend: ed25519 seed file (created if missing)")
	sock := fs.String("dstack-sock", attest.DefaultDstackSock, "dstack backend: guest agent unix socket")
	appCompose := fs.String("app-compose", "", "dstack backend: read app_compose from this file instead of the guest agent's Info")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	if *manifest == "" {
		return nil, errors.New("--manifest is required")
	}
	if (*tlsCert == "") == (*onion == "") {
		return nil, errors.New("exactly one of --tls-cert and --onion-pubkey is required")
	}
	keyURL, enabled := os.LookupEnv("LUNAR_KEY_URL")
	if enabled && keyURL != "http://keyd:18722/v1/lunar-key" {
		return nil, errors.New("LUNAR_KEY_URL must be http://keyd:18722/v1/lunar-key or unset")
	}

	var tmpl attest.Binding
	var err error
	if tmpl.ManifestSHA256, err = attest.HashFile(*manifest); err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	if *tlsCert != "" {
		if tmpl.TLSSPKISHA256, err = attest.SPKIFromPEMFile(*tlsCert); err != nil {
			return nil, fmt.Errorf("tls cert: %w", err)
		}
	} else {
		pub, err := attest.ReadOnionPubkeyFile(*onion)
		if err != nil {
			return nil, fmt.Errorf("onion pubkey: %w", err)
		}
		if tmpl.OnionPubkeySHA256, err = attest.OnionPubkeySHA256(pub); err != nil {
			return nil, err
		}
	}

	var be attest.Backend
	switch *backend {
	case attest.BackendMock:
		priv, err := attest.LoadOrCreateMockKey(*mockKey)
		if err != nil {
			return nil, fmt.Errorf("mock key: %w", err)
		}
		m := &attest.MockBackend{Priv: priv}
		fmt.Fprintln(stdout, "#### MOCK BACKEND - "+attest.MockWarningText+" ####")
		fmt.Fprintln(stdout, "mock pubkey (pin with lunar-verify --mock-pubkey):", m.PubkeyHex())
		be = m
	case attest.BackendDstack:
		be = &attest.DstackBackend{SockPath: *sock, AppComposePath: *appCompose}
		fmt.Fprintln(stdout, "dstack backend, socket", *sock)
	default:
		return nil, fmt.Errorf("unknown --backend %q (want mock or dstack)", *backend)
	}
	fmt.Fprintln(stdout, "manifest_sha256:", tmpl.ManifestSHA256)
	if tmpl.TLSSPKISHA256 != "" {
		fmt.Fprintln(stdout, "tls_spki_sha256:", tmpl.TLSSPKISHA256)
	} else {
		fmt.Fprintln(stdout, "onion_pubkey_sha256:", tmpl.OnionPubkeySHA256)
	}
	return &config{listen: *listen, handler: attest.NewHandlerWithLunarKey(tmpl, be, keyURL)}, nil
}

// run sets up and serves until ctx is done.
func run(ctx context.Context, args []string, stdout io.Writer) error {
	cfg, err := setup(args, stdout)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           cfg.handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	fmt.Fprintln(stdout, "listening on http://"+ln.Addr().String()+"/attestation")
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("attest: shutdown: %v", err)
		}
		return nil
	}
}
