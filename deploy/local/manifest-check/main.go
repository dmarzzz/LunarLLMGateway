//go:build ignore

// manifest-check validates a custom deployment manifest with zkapi-clientd's
// own loader, offline: the code paths every clientd command runs before it
// touches a wallet or the network (zkapi.ChainID, zkapi.RequireDeployment,
// zkapi.PackagedDeployment, config.DefaultVerifierURL, zkapi.New).
//
// zkapi-clientd has no offline "validate" command (config --status needs a
// saved profile and never reads the manifest; list-models needs keyd), so
// scripts/chain-up.sh runs this file inside the fork's module through a
// go build overlay, without writing into third_party/zkapi:
//
//	go run -overlay OVERLAY.json $Z/zkapi-clientd/cmd/lunar-manifest-check/main.go MANIFEST CHAIN_ID
//
// It exits 0 and prints a JSON summary when clientd accepts MANIFEST for
// --network custom on chain CHAIN_ID with direct ephemeral keys, else 1.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"

	"github.com/ethereum/zkapi/zkapi-clientd/internal/config"
	"github.com/ethereum/zkapi/zkapi-clientd/internal/zkapi"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "manifest-check:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) != 2 {
		return errors.New("usage: manifest-check MANIFEST CHAIN_ID")
	}
	path, err := filepath.Abs(args[0])
	if err != nil {
		return err
	}
	want, err := strconv.ParseUint(args[1], 10, 64)
	if err != nil {
		return fmt.Errorf("chain id %q: %w", args[1], err)
	}
	// As zkapi-clientd --deployment-manifest does before any deployment read.
	if err := os.Setenv(zkapi.DeploymentManifestEnv, path); err != nil {
		return err
	}
	const network = "custom"
	chain, err := zkapi.ChainID(network)
	if err != nil {
		return err
	}
	if chain != want {
		return fmt.Errorf("manifest chain_id %d, want %d", chain, want)
	}
	if err := zkapi.RequireDeployment(network); err != nil {
		return err
	}
	info, err := zkapi.PackagedDeployment(network)
	if err != nil {
		return err
	}
	if !info.Deployed || info.ChainID != want {
		return fmt.Errorf("deployment %s is not deployed on chain %d", info.ID, want)
	}
	verifier := config.DefaultVerifierURL(network)
	if u, err := url.Parse(verifier); err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("verifier URL %q is not https", verifier)
	}
	var raw struct {
		Privacy struct {
			Source        string `json:"ephemeral_key_source"`
			InferenceBase string `json:"openrouter_inference_base"`
			IssuerURL     string `json:"issuer_url"`
		} `json:"privacy_mode"`
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw.Privacy.Source != "direct" {
		return fmt.Errorf("ephemeral_key_source %q, want direct", raw.Privacy.Source)
	}
	for _, endpoint := range []string{raw.Privacy.InferenceBase, raw.Privacy.IssuerURL} {
		if u, err := url.Parse(endpoint); err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("privacy_mode endpoint %q is not https", endpoint)
		}
	}
	// The wallet client clientd builds for this network (no network read).
	if _, err := zkapi.New(zkapi.Config{Network: network, BridgeToken: "manifest-check-bridge-token-0123456789", HTTPClient: &http.Client{}}); err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		"network": network, "chain_id": info.ChainID, "deployment_id": info.ID,
		"contract_address": info.Contract, "protocol_server_url": info.ProtocolServerURL,
		"verifier_url": verifier, "ephemeral_key_source": raw.Privacy.Source,
		"inference_base": raw.Privacy.InferenceBase,
	})
}
