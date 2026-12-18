# LunarLLMGateway design

LunarLLMGateway is a self-hosted, zkAPI-paid LLM endpoint meant to run inside a TEE (Phala dstack). People use it through lunarproxy: their requests reach our models over Tor, and they pay from a private ETH balance that the operator cannot link to their requests.

Example: a user runs stock lunarproxy with our `zkapi-clientd` build and `ZKAPI_DEPLOYMENT_MANIFEST=lunar.json`. Each chat request then works like this:
1. Their wallet proves a payment to our vault.
2. Our zkAPI server issues a short-lived key with a spending cap from `keyd`.
3. The request goes to `keyd`, which forwards it to the model and charges the key.
4. The charge settles on chain.

## Components (all inside the box)

| piece | what | where |
|---|---|---|
| chain | anvil for the prototype, Sepolia next | `scripts/chain-up.sh` |
| vault + contracts | zkAPI `Deploy.s.sol` with the `dev` proving setup | `third_party/zkapi` (fork dmarzzz/zkapi, branch `lunar`) |
| operator services | `zkapi serverd`, `indexer`, `challenger` + `signer`, static gateway (`/config.json`, `/proofs/*`) | built from the fork, run natively |
| keyd | OpenRouter-compatible key management (`/v1/keys` create/get/patch/delete/list) plus `/v1/chat/completions` and `/v1/models`, which forward to the model upstream with per-key limit, expiry and USD usage. It also serves the model policy clientd reads (`/chat/model-tickets`, `/chat/pinned-models`) | `cmd/keyd` (Go) |
| models | an OpenAI-compatible upstream: Ollama on the orbital-one GPU for the prototype (127.0.0.1:11434), vLLM on Phala | config |
| attest | `/attestation?nonce=`: a mock quote now, dstack `/var/run/dstack.sock` on Phala. `report_data` = sha256(TLS SPKI or onion key, manifest hash, nonce) | `cmd/attest` (Go) |
| client | stock lunarproxy (github.com/vbuterin/lunarproxy main) plus our clientd build; the custom network comes from the manifest | users' machines |

## Decisions

- **Verifier: option B** (docs/VERIFIER_SPEC.md §4). The manifest's `privacy_mode.ephemeral_key_source` decides whether OA keys are required. For our network clientd stops forcing `--require-oa-org-key-source`, and serverd uses direct key mode (`--openrouter-api-base`, `--openrouter-management-key`) against `keyd`. OA's own networks keep the requirement unchanged.
- **Custom network**: our clientd honours `ZKAPI_DEPLOYMENT_MANIFEST=/path.json` (or `--deployment-manifest`). The manifest also sets the inference base URL. lunarproxy stays unmodified and passes the variable to its children through `--env-file`.
- **Retries, our network only** (`ephemeral_key_source` is `direct`; OA's networks behave as before). The companion reads the price quote again when the feed's round moves during the read, and drops a cached quote the server refused: serverd accepts only the latest finalized round, so a client that kept its quote failed for up to 15 minutes after each hourly round. clientd opens the inference connection up to three times, but only while no byte of the request body was read. A request that may have been sent is never repeated.
- **No hosted rewriter**: the model runs in the same attested box as the zkAPI server, so the TEE is the privacy boundary. Users may still run a local rewriter.
- **Pretend TEE first**: on orbital-one everything runs as user processes (no docker access, no sudo there). The same services get Dockerfiles and a compose with digest-pinned images for Phala. The attest service has a `mock` backend and a `dstack` backend.
- **TLS**: the client requires HTTPS endpoints. The prototype uses a local CA (`scripts/local-ca.sh`) trusted by the client process only. On Phala, TLS terminates inside the CVM (`-<port>s` passthrough or dstack-ingress), never in Phala's gateway.
- **Trust users accept** (written into README): Intel TDX + Phala KMS, our published compose, and the `dev` proving setup, which may have an undestroyed trapdoor. Test money only until a ceremony setup exists.

## Conventions

- Go module `github.com/dmarzzz/LunarLLMGateway`, standard library first, gofmt, `go vet` clean, tests next to code.
- Every build and test runs on orbital-one via `scripts/ob '<cmd>'` (it syncs the tree, then runs it there). Nothing heavy runs on the Mac.
- Runtime state on the box lives under `~/LunarLLMGateway/run/` (never synced, never committed). Ports: pick from 18700-18799.
- Changes to `third_party/zkapi` stay small and on branch `lunar`. Each one keeps OA networks' behaviour identical and comes with a test.
- Never delete pre-existing data or processes on orbital-one outside `run/`. Do not touch the existing `lunarproxy-*` user services, the Ollama on :11434 (only use it), or anything owned by other users.
- Commits: author `dmarzzz <22778355+dmarzzz@users.noreply.github.com>`, `area: description` subject, no AI trailer. Never push.

## Open issues found in review (read before e2e work)

- **Lease inference base mismatch (found reviewing the operator stack, unresolved when that goal closed).** `scripts/stack-up.sh` starts serverd with `--openrouter-api-base http://127.0.0.1:$KEYD_PORT`. serverd hands out `{base}/v1` as every lease's `openrouter_api_base` (`openrouter.rs` `inference_base`, `processor_v2.rs:1432`), and the companion rejects any lease whose base does not match the manifest's `openrouter_inference_base` (`service.rs:2888-2893`), which is the https edge URL. As written, every direct-mode lease on our network fails. serverd has a single base for both key management and inference, so the fix is to point it at keyd through the https edge (route `/v1/keys*` to keyd there) and have serverd trust the local CA (`SSL_CERT_FILE` if its TLS stack reads it; check), or another fix that makes the lease base equal the manifest URL. The e2e goal may change `scripts/stack-up.sh` and `cmd/edge` for this fix, even though they belong to the stack goal; commit them separately as `stack: ...`.
- **Implementers: read the review before every fix round.** Review feedback does not always reach the implementer's prompt (seen on the operator stack: four rounds re-ran the checks and changed nothing while a blocking issue stood). Before starting work on a goal, and at the start of every round after the first, run `sqlite3 build/smithers.db "select iteration, approved, blocking_issues, lens_findings from review where node_id='<goal-id>:build-review' order by rowid desc limit 6"` from the repo root and resolve every blocking issue listed, or say in the summary why it is wrong, citing code. "All checks pass" is not an answer to a blocking issue.
- **The repo and the fork are public (since 2026-12-18 18:55).** github.com/dmarzzz/LunarLLMGateway (branch `build-gateway`) and github.com/dmarzzz/zkapi branch `lunar`, which holds the submodule commit; a fresh `git clone` plus `git submodule update --init third_party/zkapi` was tested and works. Any review finding that says `lunar` is unpublished is out of date: document the plain clone, not a bundle workaround. New fork commits must be pushed by the operator before the docs rely on them; agents still never push.
- **README framing (dmarz, 2026-12-18, replaces the earlier "sell inference" pitch).** The README is about exposing inference from your own GPUs in a way that preserves privacy, not about selling. Keep it technically exact about what lunarproxy, Tor, zkAPI and the gateway each do, and put every privacy property next to what still leaks. No marketing tone. "You" is the GPU owner; the people who send requests are "users". Correct facts; do not bring back the sales pitch.
- **README layout (dmarz, 2026-12-18).** Lunar south pole banner (real LOLA terrain, permanently shadowed craters), one-line headline, what it hides and what it does not, how a request works, setup, what users run, what is in the box, trust model. Correct facts; keep the shape.
- **One full zkAPI test run per review round.** Three `cargo test -p zkapi-companion` runs at once were seen on the box on 2026-12-18; each takes about 28 cores, so they slow each other down. The runs-it reviewer runs the full suite. The correctness and security reviewers run only the specific tests a finding needs, and start no full run while `pgrep -f deps/zkapi_companion` shows one.
- **Final fix, round 1: state after attempt 1 hit its 90-minute limit (2026-12-18 21:51).** All its work is committed; attempt 2 continues from there. Done: the README claim about prompt logs (766f5f5); the intermittent 502 on the first chat over Tor, addressed by the zkapi commits 4c578af (price-feed round change) and cd2c32f (connection that never opened) with 73ab7bc naming the failing leg; the load-sensitive companion test, in 4c578af. `scripts/e2e-tor.sh` finished with settlement ok at 21:34 after those commits (`run/e2e-tor/results`). Not confirmed: a full `cargo test -p zkapi-companion` run after the fix. Check these commits, do what is missing, then return the report; the reviewers repeat the long end-to-end runs. Keep any one attempt well under 90 minutes.
