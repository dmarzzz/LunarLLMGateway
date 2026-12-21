# Request path

```
app → lunarproxy → zkapi-clientd + walletd
                         │
                         ├─ proof → edge → serverd → private keyd management API
                         └─ chat  → edge → keyd    → Ollama or vLLM

vault → indexer → serverd
vault → challenger → signer → vault
```

The [pinned fork](third_party/zkapi) reads a custom network from
`ZKAPI_DEPLOYMENT_MANIFEST`. The client pins the manifest bytes and checks
that each lease advertises its inference URL. Direct issuance needs no
separate org verifier. The client schema still requires an HTTPS
`verifier_url`, so new manifests reuse the server address.

`serverd` uses `--openrouter-api-base` to create, meter and retire keys.
This address identifies the issuer in the ledger. The public edge never
forwards `/v1/keys`. The separate `--openrouter-inference-base` controls
which endpoint the client receives. Changing the management address requires
[draining outstanding leases](docs/OPERATING.md#upgrade).

`keyd` stores key hashes, usage and limits. It reserves the maximum cost
under a lock before streaming. Disabled and expired keys keep their totals
until settlement explicitly deletes them. The gateway uses one writer per
state directory and one server database per vault. Keep the challenger and
signer running while users exit.

The local stack uses Anvil and mock evidence. The Phala deployment uses
Sepolia and binds the client nonce, manifest hash and endpoint key to the
CPU quote. See [verification](docs/PHALA.md#7-verify) for what a client can
check and [the original design study](docs/VERIFIER_SPEC.md) for the
alternatives considered.
