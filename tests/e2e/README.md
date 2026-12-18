# e2e: stock lunarproxy pays the local vault and chats through keyd

`scripts/e2e.sh` is the gate. Run it on orbital-one:

    scripts/ob 'bash scripts/e2e.sh'

It starts from scratch every time (`build-zkapi.sh`, `chain-up --fresh`,
`stack-up`), takes about 5 minutes (the deposit and the settlement wait
dominate; a cold first build of the fork adds its own time),
prints a `check | result | detail` table and exits non-zero if any check
FAILs. The operator stack stays up afterwards; the e2e processes are stopped.
A second run (`OB_NOSYNC=1 scripts/ob 'bash scripts/e2e.sh'`) repeats it.

## What it proves

| check | how |
|---|---|
| `binaries` | `scripts/build-zkapi.sh` rebuilds `run/bin` from the synced fork (seconds when nothing changed), so the gate never passes on stale binaries. The commit in `run/bin/VERSIONS.txt` is the box-only git base, not the synced `lunar` commit; the sha256 sums identify the binaries. |
| `stack` | `scripts/chain-up.sh --fresh` and `scripts/stack-up.sh` succeed. |
| `lunarproxy-upstream` | `run/e2e/lunarproxy` is a clone of github.com/vbuterin/lunarproxy whose HEAD equals `git ls-remote ... refs/heads/main` and whose `git status --porcelain` is empty, before and after `go build`. It is never modified. |
| `profile` | our `zkapi-clientd` (`run/bin`) makes the zkapi profile `run/e2e/zkapi` with `config --setup --network mainnet`, reading `ZKAPI_DEPLOYMENT_MANIFEST=run/deploy/lunar.json`. |
| `funding` | as a user does it: `lunarproxy config --transport direct --zkapi-mode mainnet --env-file run/e2e/client.env`, then `lunarproxy deposit zkapi` prints the deposit banner; 1 ETH from anvil account 1 is sent there; the deposit completes; `lunarproxy start` (no `--verbose`) reports `zkapi: daemon ready` and serves. `B0` is the wallet's private balance in gwei. |
| `reply` | a chat through lunarproxy (`127.0.0.1:18730/v1/chat/completions`, like every prompt here it carries a unique canary) returns HTTP 200, non-empty content, model `qwen2.5:7b`. |
| `stream` | a `stream: true` chat returns >= 2 SSE `data:` chunks, a content delta and `[DONE]`. |
| `cap-refusal` | a request with `max_tokens` 1e8 (worst case far above the lease cap) gets a 402 JSON error and no completion; any other status fails. `run/logs/keyd.log` must show keyd's own 402 with the spending-limit reason on a lease key, since the client only sees a generic message. |
| `reply-after-refusal` | the next chat after the refusal is served again (as `reply`), normally on a new lease, so more than one nonzero lease is settled. |
| `keyd-usage` | for every lease in serverd's `run/zkapi/server.db`, keyd's `GET /v1/keys/{hash}` (management key from `run/secrets/keyd.env`) shows the key, with usage > 0 in total. Snapshot kept in `run/e2e/results/keyd_usage.json`. |
| `settlement` | `tests/e2e/assert_settlement.py`: every lease is `finalized` with `charge_applied`; `usage_usd` equals keyd's usage; `charge_applied` equals the rounded usage exactly; total > 0 and each charge <= `REQUEST_CHARGE_CAP`. |
| `balance-delta` | the wallet's settled session events sum to the same charge, and `B0 - B1` (wallet balance before and after, gwei) equals it exactly. |
| `withdraw-drill` | `zkapi-clientd withdraw --to <fresh address> --fees wallet`, then `--approve <quote>`: the fresh address receives exactly the private balance left after settlement (`B1` gwei). SKIP only when the CLI has no `--approve` option; any failure after that, the quote included, is a FAIL. |
| `host-untouched` | the `lunarproxy-direct` and `lunarproxy-ollama` user services have the same main PIDs before and after. |
| `no-prompt-logging` | after everything stopped, no file under `run/` (the lunarproxy clone excluded) holds the canary that the reply, stream and refused prompts carried, except lunarproxy's own transcript `run/e2e/transcript.log`. A planted control file first proves the scan finds it, and a file the scan cannot read is a FAIL. |

The request and response bodies are never written to disk by the e2e client
(`scripts/lib/e2e_client.py`); results carry status codes, counts and the model.

## Rounding rule

serverd charges a lease from the USD usage keyd reports (`pricing.rs`
`usd_to_micro_usd`, `native_billing.rs` `charge_units`):

    micro_usd = max(1, ceil(usage_usd * 1e6))         (0 when usage is 0)
    gwei      = ceil(micro_usd * units_per_eth * 10^decimals / (answer * 1e6))

with the lease's own billing quote (`units_per_eth` 1e9, `decimals` 8, the mock
feed's `answer` 3000e8): at $3000/ETH one micro-USD is 1/3 gwei, so the
smallest nonzero charge is 1 gwei, and the gate costs about 7 gwei: the chat plus
stream (about 13 micro-USD on one lease) 5, the refused request 0, the chat after
it (about 4 micro-USD on its own lease) 2. The check is exact, not
approximate, and the wallet's balance must drop by exactly the sum of the
charges.

## Ports and state

| port | what |
|---|---|
| 18730 | lunarproxy's OpenAI-compatible API |
| 18731 | zkapi-clientd serve (`--zkapi-port`) |
| 18732 | zkapi-walletd (the profile's `zkapi.client_url`; its default 8790 is the stock lunarproxy listen port, held on orbital-one by the `lunarproxy-direct` service) |

Everything of the user side lives under `run/e2e/` (`HOME`, `XDG_RUNTIME_DIR`
and `LUNARPROXY_CONFIG` point there). The script signals only processes named
`lunarproxy`, `zkapi-clientd` or `zkapi-walletd` whose command line names a
path under `run/e2e/`; `~/lunarproxy`, `~/lunarproxy-run`, the
`lunarproxy-*` services and Ollama are never touched.

## Requirements outside this directory

- `scripts/stack-up.sh` points serverd's `--openrouter-api-base` at keyd's TLS
  origin on the edge (`https://127.0.0.1:18714`, with `SSL_CERT_FILE` on the
  local CA), so leases carry the manifest's inference base.
- The fork (`third_party/zkapi`, branch `lunar`) lets a custom manifest's
  loopback endpoints bypass the companion's public-HTTPS-only bridge
  (`NO_PROXY` of loopback hosts, set by clientd only for a manifest from
  `ZKAPI_DEPLOYMENT_MANIFEST`, accepted by walletd only when it lists numeric
  loopback addresses) and accepts the manifest's own chain in funding
  payment requests. OA's packaged networks are unchanged.
