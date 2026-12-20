<p align="center">
  <img src="docs/assets/banner.avif" width="100%" alt="lunar llm gateway, over a map of the Moon's south pole: sunlight circles the terrain and never reaches the outlined craters, where small colored lights sit in the dark">
</p>

# LunarLLMGateway

Run an OpenAI-compatible model on your own hardware and let people pay from
a shared [zkAPI](https://github.com/ethereum/zkapi) vault without creating
an account. Applications talk to [lunarproxy](https://github.com/vbuterin/lunarproxy)
on the user's computer. You run the gateway and set the model prices.

**Test money only.** The development proof setup may let its creator forge
withdrawals. Never send real ETH. A local operator can read prompts.

## Run your own gateway

| Start here | What you get |
|---|---|
| [Linux with an existing model](#linux-with-an-existing-model) | A private Anvil test chain, payment gateway and three Tor onion services. No domain or inbound port needed. |
| [Phala Cloud](docs/PHALA.md) | Sepolia, TLS passthrough by default, optional Tor, and vLLM serving `gpt-oss-120b` on an H200. Requires a funded Cloud account. |
| [Connect to someone else's gateway](docs/USING.md) | Linux client setup, verification, deposit, chat and withdrawal. |

### Try the model gateway with Go alone

For a local smoke test you only need Go 1.25+ and a running OpenAI-compatible
model. From this checkout, run the metering service on loopback.

```sh
KEYD_MANAGEMENT_KEY="$(openssl rand -hex 32)" go run ./cmd/keyd \
  --config deploy/local/keyd.json --state-dir run/standalone
```

In another terminal, `curl -fsS http://127.0.0.1:18722/readyz` checks that
the model is available. Stop with Ctrl-C before starting the full stack.
This is a private management port. Keep it on loopback. The full setup below
adds the public edge, payments and Tor.

### Linux with an existing model

Start with a fresh Linux host and the [toolchain](docs/BUILD.md#box-toolchain).
The default upstream is Ollama at `http://127.0.0.1:11434/v1`.

```sh
# Use the branch or tag you reviewed, including its exact zkAPI revision.
git clone --recurse-submodules --branch YOUR_REF https://github.com/dmarzzz/LunarLLMGateway.git
cd LunarLLMGateway
ollama pull qwen2.5:7b
bash scripts/onion-up.sh
bash scripts/stack-status.sh
```

Already serving another model? Skip the pull and edit
[`deploy/local/keyd.json`](deploy/local/keyd.json) before startup. Set
`upstream_base` to the API root ending in `/v1`. Use the exact ID from
its `/models` response in both `prices` and `tiers`. Prices are USD per
million input and output tokens.

On startup the gateway builds the pinned fork, creates or restores the vault,
prints three onion addresses and checks them over Tor. Status checks that
the upstream lists your models. To test streaming and metering on the default
model **before taking deposits**, run this short inference test.

```sh
KEYD_LIVE_UPSTREAM=http://127.0.0.1:11434/v1 KEYD_LIVE_MODEL=qwen2.5:7b \
  go test -count=1 -run '^TestLiveOllama$' -v ./internal/keyd
```

[Give a user access](docs/OPERATING.md#give-someone-access) or
[run the payment tests](docs/OPERATING.md#tests) on a disposable instance.
Keep `run/` private. **Upgrading an existing gateway?**
[Drain old leases before switching versions](docs/OPERATING.md#upgrade).

## What a chat costs

A client proves that a vault deposit can cover a spending limit. The proof
doesn't name the deposit. The server issues a key for five minutes and
settles its usage against the private balance.

- **Authorization.** The local tier 1 budget is $1. At the test price of
  $3,000 per ETH, that rounds up to 333,334 gwei. The 50,000 gwei contract
  setting is a floor. It doesn't cap a lease at $0.15.
- **Charge.** `keyd` reserves a maximum before forwarding each request.
  Normally it bills the upstream's reported token counts, up to the
  reservation. If a stream disconnects before usage arrives or the model
  omits usage, the full reservation can be charged. That estimate allows
  one input token per request byte plus 64 and the effective output limit.
  For a short answer the difference can be substantial.

## Trust model

### Who sees what

- **Network.** An onion connection hides the client's network address from
  the gateway. Direct TLS exposes the source address to the network endpoint.
  Both paths reveal request timing and size. On Phala the manifest selects
  one paid route. Finding the manifest over Tor doesn't put TLS inference
  on an onion service.
- **Payment.** The operator knows which requests share a key and their cost.
  Deposits and withdrawals are public. With few users, timing and amounts
  can identify a depositor. With one depositor there is no anonymity set.
- **Prompts.** The model processes plaintext. The local operator controls the
  host and can inspect memory and model logs. The integration tests scan
  gateway files for a prompt marker. They cannot rule out external logging.
  The client may print prompt text locally.

### What users trust

The local attestation is a mock. On Phala, `lunar-verify` checks CPU evidence,
deployment pins and endpoint binding. It does **not** verify the GPU,
model weights or individual inference results. Check the
[image provenance and trust assumptions](docs/PHALA.md#what-a-user-has-to-trust)
and [client CA isolation](docs/PHALA.md#8-use-it) before sending prompts.

[Architecture](DESIGN.md) · [Build](docs/BUILD.md) · [Operations](docs/OPERATING.md) · [Tests](tests/e2e/README.md)


---

The header shows the Moon's south pole, drawn from NASA
[LOLA elevation data](https://pgda.gsfc.nasa.gov/products/90). The outlined craters
are permanently shadowed regions, where sunlight never arrives.
