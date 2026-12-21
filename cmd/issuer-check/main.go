// Command issuer-check tests a key issuer against the contract zkAPI's
// server expects (docs/ISSUER-CONTRACT.md). It takes a management base URL
// and reads the management key from the ISSUER_MANAGEMENT_KEY environment
// variable, never from argv.
package main

import (
	"os"

	"github.com/dmarzzz/LunarLLMGateway/internal/issuercheck"
)

func main() {
	os.Exit(issuercheck.Main(os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}
