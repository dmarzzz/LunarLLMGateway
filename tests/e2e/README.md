# End-to-end tests on the local Anvil chain

Both tests use stock lunarproxy, our pinned zkAPI fork and Ollama with
`qwen2.5:7b`. Anvil account 1 funds a fresh wallet with 1 test ETH,
then sends 0.05 test ETH for withdrawal fees. Use an isolated box with no
other payments. Each run replaces the previous test wallet on its route and
counts every lease created after the first database snapshot as its own.

| Command on the Linux box | What happens |
|---|---|
| `bash scripts/e2e.sh --fresh` | **Erases the chain and every balance.** Rebuilds the fork, deploys a fresh vault, starts the stack and tests direct chat, streaming, refusal, settlement and withdrawal. Stop the services and onion stack first. |
| `bash scripts/e2e-tor.sh` | Uses the manual stack started by `scripts/onion-up.sh`. Tests the onion endpoints, attestation, chat, streaming, settlement and withdrawal. |
| `bash scripts/e2e-tor.sh --against-running` | Uses the active systemd services. Leaves serverd running. |
| `bash scripts/e2e-tor.sh --crash-test` | **Kills serverd** with a new lease open, restarts via `onion-up.sh`, then checks settlement. Manual stack only. Mutually exclusive with `--against-running`. |

For remote tests, set `OB_HOST` and prefix the quoted command with
`scripts/ob` to use the code already on the box. Each test stops its own clients and leaves the operator
stack running. A failed check makes the script exit nonzero.

## What both tests check

- A reply must have text and a matching model. A stream must have at least
  two data events, a content delta, reported usage and `[DONE]`.
- The sum of the replies’ prompt and completion token counts at the local
  prices ($0.05 and $0.10 per million) must match the sum of the keys’ usage.
  The watcher reads each key's limit and usage from the local management API
  before settlement deletes it. Results are in `results/keyd_usage.json`.
- For each lease, the tier-1 budget is $1. Round up to whole gwei at the
  quoted ETH price and take the greater of that and `REQUEST_CHARGE_CAP`,
  the 50,000 gwei floor. At $3,000/ETH the lease must authorize 333,334 gwei.
  Converted back to whole microdollars, the issued limit must be $1.000002
  in both serverd and keyd.
- Each lease must finalize. Its charge must equal the reported usage rounded
  up first to whole microdollars, then to whole gwei, within that lease's
  bound. The total must be positive and match the settled wallet events
  and the wallet's balance decrease. See `results/settlement.json`.
- Withdrawal must complete and pay the entire remaining private balance to
  a fresh address. The local signing account pays gas separately.
- A scan for the plaintext marker in every test prompt must find only a
  planted control file under `run/`. The lunarproxy source clone and current
  test transcript are excluded. Model server logs outside `run/` are outside
  this check. The host's own lunarproxy services must retain their PIDs.

## Differences between runs

Direct mode uses ports 18730–18732 and writes under `run/e2e/`. Asking for
10.1 million output tokens ($1.01) must return HTTP 402 with a JSON error and
a spending-limit refusal in keyd's log. The next request for 9.9 million
($0.99) must work. Keyd forwards at most 1,024 tokens to the model.

Tor uses ports 18740–18742 and writes under `run/e2e-tor/`. It checks the
mock attestation against the correct and an incorrect onion key, verifies the
SOCKS settings and samples connections every 0.2 seconds, checking the
withdrawal route separately. Sampling can miss short connections.
`results/latency.json` records the first chat, two
identical repeats and a separate stream in a new conversation. The stream
reports time to first content and total elapsed time. Repeats can reuse a
lease but do not establish reuse.

Both paths send key management directly to the private keyd listener on
18722. The inference URL in a lease must match the client's manifest,
including the `/v1` suffix.
