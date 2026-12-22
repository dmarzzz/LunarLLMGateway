// Command edge is the prototype's TLS front: one process, four TLS listeners
// (the public origins the deployment manifest pins), each routing a fixed set
// of paths to a plain-HTTP loopback backend or to static content.
//
//	rpc      (rpc_url)                   POST /                -> anvil, only the
//	                                     methods in rpcMethods (rpc.go)
//	server   (protocol_server_url)       /health, /v1/attestation, /v2/*  -> serverd
//	                                     /v1/tree/*            -> indexer
//	                                     /config.json          <- the public manifest
//	                                     /proofs/{request.pk,withdrawal.pk,manifest.json} <- proof setup
//	indexer  (indexer_url)               /health, /v1/tree/*   -> indexer
//	keyd     (issuer_url, inference base) /v1/models, /v1/chat/completions,
//	                                     /chat/model-tickets,
//	                                     /chat/pinned-models, /healthz -> keyd
//	                                     /attestation          -> attest, or with
//	                                     --attest=none the fixed 404 of noAttestation
//
// Everything else is 404 (serverd's /metrics and /v1/dashboard/* included).
// There is no access log; errors are logged as fixed text without URLs,
// query strings or client addresses.
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Roles, one per TLS listener.
const (
	roleRPC     = "rpc"
	roleServer  = "server"
	roleIndexer = "indexer"
	roleKeyd    = "keyd"
)

var roles = []string{roleRPC, roleServer, roleIndexer, roleKeyd}

// noAttest is the --attest value of a deployment outside a confidential VM
// (docs/PLAIN.md). /attestation then answers 404 with noAttestation and no
// field of an evidence document, so lunar-verify fails and prints the reason.
const (
	noAttest      = "none"
	noAttestation = "no attestation in this deployment: it does not run in a confidential VM and the operator can read prompts"
)

// config holds the backends and static content the routes use. Backend
// values are base URLs (http://127.0.0.1:port).
type config struct {
	anvil, serverd, indexer, keyd, attest string
	staticConfig                          string // public manifest served as /config.json
	proofsDir                             string // proof setup dir served under /proofs/
	errorLog                              *log.Logger
}

// proofFiles are the only files served under /proofs/, with their types.
var proofFiles = map[string]string{
	"request.pk":    "application/octet-stream",
	"withdrawal.pk": "application/octet-stream",
	"manifest.json": "application/json",
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		fmt.Fprintln(os.Stderr, "edge:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("edge", flag.ContinueOnError)
	certFile := fs.String("cert", "run/ca/leaf.crt", "TLS certificate (PEM)")
	keyFile := fs.String("key", "run/ca/leaf.key", "TLS private key (PEM)")
	var cfg config
	fs.StringVar(&cfg.staticConfig, "static-config", "run/deploy/lunar.json", "public manifest served as /config.json")
	fs.StringVar(&cfg.proofsDir, "proofs-dir", "", "proof setup directory served under /proofs/ (required)")
	fs.StringVar(&cfg.anvil, "anvil", "127.0.0.1:18710", "anvil JSON-RPC backend host:port")
	fs.StringVar(&cfg.serverd, "serverd", "127.0.0.1:18720", "zkapi serverd backend host:port")
	fs.StringVar(&cfg.indexer, "indexer", "127.0.0.1:18721", "zkapi indexer backend host:port")
	fs.StringVar(&cfg.keyd, "keyd", "127.0.0.1:18722", "keyd backend host:port")
	fs.StringVar(&cfg.attest, "attest", "127.0.0.1:18723", "attest backend host:port, or none: /attestation answers 404 and says that there is no attestation")
	listens := map[string]*string{
		roleRPC:     fs.String("rpc-listen", "127.0.0.1:18711", "TLS listen address of the RPC origin"),
		roleServer:  fs.String("server-listen", "127.0.0.1:18712", "TLS listen address of the protocol server origin"),
		roleIndexer: fs.String("indexer-listen", "127.0.0.1:18713", "TLS listen address of the indexer origin"),
		roleKeyd:    fs.String("keyd-listen", "127.0.0.1:18714", "TLS listen address of the keyd origin"),
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	if cfg.proofsDir == "" {
		return errors.New("--proofs-dir is required")
	}
	if _, err := os.Stat(cfg.staticConfig); err != nil {
		return fmt.Errorf("static config: %w", err)
	}
	for name := range proofFiles {
		if _, err := os.Stat(filepath.Join(cfg.proofsDir, name)); err != nil {
			return fmt.Errorf("proofs dir: %w", err)
		}
	}
	cert, err := tls.LoadX509KeyPair(*certFile, *keyFile)
	if err != nil {
		return fmt.Errorf("tls: %w", err)
	}
	cfg.errorLog = newErrorLog(os.Stderr)
	tlsCfg := newTLSConfig(cert)

	servers := make([]*http.Server, 0, len(roles))
	errc := make(chan error, len(roles))
	for _, role := range roles {
		h, err := newMux(role, &cfg)
		if err != nil {
			return err
		}
		ln, err := net.Listen("tcp", *listens[role])
		if err != nil {
			for _, s := range servers {
				_ = s.Close()
			}
			return err
		}
		srv := newServer(h, tlsCfg, cfg.errorLog)
		servers = append(servers, srv)
		fmt.Fprintf(os.Stderr, "edge: %s listening on https://%s\n", role, ln.Addr())
		go func() {
			if err := srv.ServeTLS(ln, "", ""); !errors.Is(err, http.ErrServerClosed) {
				errc <- fmt.Errorf("%s listener: %w", role, err)
			}
		}()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var runErr error
	select {
	case runErr = <-errc:
	case <-ctx.Done():
		fmt.Fprintln(os.Stderr, "edge: shutting down")
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for _, s := range servers {
		wg.Add(1)
		go func(s *http.Server) {
			defer wg.Done()
			if err := s.Shutdown(shutdownCtx); err != nil {
				_ = s.Close()
			}
		}(s)
	}
	wg.Wait()
	return runErr
}

func newTLSConfig(cert tls.Certificate) *tls.Config {
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
		NextProtos:   []string{"h2", "http/1.1"},
	}
}

// newServer has no WriteTimeout: streamed completions may run long.
func newServer(h http.Handler, tlsCfg *tls.Config, errorLog *log.Logger) *http.Server {
	return &http.Server{
		Handler:           h,
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          errorLog,
	}
}

// fixedWriter replaces every log line with a fixed classification, so
// net/http's messages (which may name client addresses or URLs) never reach
// the log.
type fixedWriter struct{ w io.Writer }

func (f fixedWriter) Write(p []byte) (int, error) {
	msg := "edge: http server error\n"
	switch {
	case bytes.HasPrefix(p, []byte("edge: ")) && !bytes.ContainsAny(p, "/?."):
		// The edge's own fixed messages, which never carry request data.
		msg = string(p)
	case bytes.Contains(p, []byte("TLS handshake error")):
		msg = "edge: tls handshake error\n"
	case bytes.Contains(p, []byte("panic")):
		msg = "edge: handler panic\n"
	}
	if _, err := io.WriteString(f.w, msg); err != nil {
		return 0, err
	}
	return len(p), nil
}

func newErrorLog(w io.Writer) *log.Logger {
	return log.New(fixedWriter{w}, "", 0)
}

// newMux returns the fixed route table of one listener role.
func newMux(role string, cfg *config) (http.Handler, error) {
	if cfg.errorLog == nil {
		cfg.errorLog = newErrorLog(io.Discard)
	}
	mux := http.NewServeMux()
	notFound := http.HandlerFunc(writeNotFound)
	switch role {
	case roleRPC:
		anvil, err := newProxy(role, cfg.anvil, cfg.errorLog)
		if err != nil {
			return nil, err
		}
		mux.Handle("POST /{$}", allowRPC(anvil))
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/" {
				w.Header().Set("Allow", http.MethodPost)
				writeError(w, http.StatusMethodNotAllowed, "method not allowed")
				return
			}
			writeNotFound(w, r)
		})
	case roleServer:
		serverd, err := newProxy(role, cfg.serverd, cfg.errorLog)
		if err != nil {
			return nil, err
		}
		indexer, err := newProxy(role, cfg.indexer, cfg.errorLog)
		if err != nil {
			return nil, err
		}
		mux.Handle("/health", serverd)
		mux.Handle("/v1/attestation", serverd)
		mux.Handle("/v2/", serverd)
		mux.Handle("/v1/tree/", indexer)
		mux.HandleFunc("/config.json", cfg.serveConfig)
		mux.HandleFunc("/proofs/{name}", cfg.serveProof)
		mux.Handle("/", notFound)
	case roleIndexer:
		indexer, err := newProxy(role, cfg.indexer, cfg.errorLog)
		if err != nil {
			return nil, err
		}
		mux.Handle("/health", indexer)
		mux.Handle("/v1/tree/", indexer)
		mux.Handle("/", notFound)
	case roleKeyd:
		keyd, err := newProxy(role, cfg.keyd, cfg.errorLog)
		if err != nil {
			return nil, err
		}
		attest := http.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, http.StatusNotFound, noAttestation)
		}))
		if cfg.attest != noAttest {
			if attest, err = newProxy(role, cfg.attest, cfg.errorLog); err != nil {
				return nil, err
			}
		}
		for _, p := range []string{"/v1/models", "/v1/chat/completions",
			"/chat/model-tickets", "/chat/pinned-models", "/healthz"} {
			mux.Handle(p, keyd)
		}
		mux.Handle("/attestation", attest)
		mux.Handle("/", notFound)
	default:
		return nil, fmt.Errorf("unknown role %q", role)
	}
	return rejectDotSegments(mux), nil
}

// rejectDotSegments answers 404 to any path with "." or ".." segments
// (decoded), instead of the mux's redirect to the cleaned path.
func rejectDotSegments(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, seg := range strings.Split(r.URL.Path, "/") {
			if seg == "." || seg == ".." {
				writeNotFound(w, r)
				return
			}
		}
		if strings.Contains(r.URL.Path, "//") {
			writeNotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// newProxy streams to a loopback backend. FlushInterval -1 flushes every
// write, so server-sent events pass through unbuffered.
func newProxy(role, backend string, errorLog *log.Logger) (http.Handler, error) {
	target, err := url.Parse("http://" + backend)
	if err != nil || target.Host == "" {
		return nil, fmt.Errorf("%s backend %q is not host:port", role, backend)
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 180 * time.Second,
	}
	msg := "edge: " + role + ": backend unavailable"
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host
		},
		Transport:     transport,
		FlushInterval: -1,
		ErrorLog:      errorLog,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			errorLog.Print(msg)
			writeError(w, http.StatusBadGateway, "backend unavailable")
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// By default an HTTP/1 server closes the request body when the response
		// starts. The transport may still be reading that body's EOF; it then
		// aborts the backend connection and the response is cut short. Writers
		// without the method (HTTP/2 needs none) are left as they are.
		_ = http.NewResponseController(w).EnableFullDuplex()
		proxy.ServeHTTP(w, r)
	}), nil
}

func (cfg *config) serveConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	f, err := os.Open(cfg.staticConfig)
	if err != nil {
		cfg.errorLog.Print("edge: config.json unavailable")
		writeError(w, http.StatusServiceUnavailable, "config unavailable")
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "config unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	http.ServeContent(w, r, "", st.ModTime(), f)
}

func (cfg *config) serveProof(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	ctype, ok := proofFiles[name]
	if !ok {
		writeNotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	f, err := os.Open(filepath.Join(cfg.proofsDir, name))
	if err != nil {
		cfg.errorLog.Print("edge: proof file unavailable")
		writeError(w, http.StatusServiceUnavailable, "proof file unavailable")
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "proof file unavailable")
		return
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Access-Control-Allow-Origin", "*")
	http.ServeContent(w, r, "", st.ModTime(), f)
}

func writeNotFound(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusNotFound, "not found")
}

func writeError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	fmt.Fprintf(w, "{\"error\":%q}\n", msg)
}
