/**
 * The LunarLLMGateway build, as data. Each Goal becomes research -> plan ->
 * ReviewLoop[correctness, security, empirical] -> objective checks in
 * workflow.tsx. Goals in a parallel stage own disjoint paths (`owns`) and only
 * ever `git add` those paths, so concurrent commits cannot collide.
 *
 * `checks` run from the Mac. They are the gate the panel cannot talk its way
 * past: a failing build, test or e2e assertion is a failing check.
 */
import { ROOT } from "./agents.ts";

export type Goal = {
  id: string;
  title: string;
  owns: string[]; // repo-relative paths this goal may create/modify and commit
  intent: string;
  acceptance: string[];
  checks: { id: string; command?: string; label?: string }[];
};

export type Stage = { name: string; parallel: boolean; goals: Goal[] };

const OB = `cd ${ROOT} && scripts/ob`;
const sh = (c: string) => `bash -lc ${JSON.stringify(c)}`;

export const STAGES: Stage[] = [
  // ─────────────────────────────────────────────── Stage 0: baselines
  {
    name: "0 · baselines",
    parallel: true,
    goals: [
      {
        id: "g0a-zkapi-baseline",
        title: "Build the zkapi fork on orbital-one and pass its own acceptance suite unchanged",
        owns: ["scripts/build-zkapi.sh", "docs/BUILD.md"],
        intent:
          "Before we change anything, prove the upstream stack works on orbital-one (linux/arm64, Rust " +
          "via rustup with the repo's pinned toolchain, Node 24 at ~/.local/opt/node24, Foundry at ~/.foundry). " +
          "Write scripts/build-zkapi.sh: an idempotent script that builds, from third_party/zkapi, every binary " +
          "the operator stack and the client need (the `zkapi` CLI with serverd/indexer/challenger/signer " +
          "subcommands or whatever the repo's docker/aws compose runs; zkapi-walletd with " +
          "`--features zkapi-proof/dev-setup`; zkapi-clientd via go build) into run/bin/ on the box, and prints " +
          "their versions. Then run the upstream acceptance harness (`npm run test:e2e:v2`, see " +
          "third_party/zkapi/docs/v2-acceptance.md) on orbital-one and get it green WITHOUT modifying the fork. " +
          "If it needs something missing on the box (a package that would need sudo), find a user-level way. " +
          "Record exact commands, durations and any workaround in docs/BUILD.md.",
        acceptance: [
          "scripts/build-zkapi.sh exits 0 on orbital-one and run/bin contains the operator, walletd (dev-setup) and clientd binaries",
          "upstream `npm run test:e2e:v2` passes on orbital-one with third_party/zkapi unmodified",
          "docs/BUILD.md lists the commands, durations and workarounds",
        ],
        checks: [
          { id: "build", command: sh(`${OB} 'bash scripts/build-zkapi.sh'`), label: "build-zkapi.sh" },
          { id: "unmodified", command: sh(`cd ${ROOT}/third_party/zkapi && test -z "$(git status --porcelain)"`), label: "fork untouched" },
          { id: "acceptance", command: sh(`${OB} 'cd third_party/zkapi && npm run test:e2e:v2'`), label: "upstream acceptance green" },
        ],
      },
    ],
  },

  // ─────────────────────────────────────────────── Stage 1: components
  {
    name: "1 · components",
    parallel: true,
    goals: [
      {
        id: "g1a-keyd",
        title: "keyd: OpenRouter-compatible key management + metered inference over an OpenAI-compatible upstream",
        owns: ["go.mod", "go.sum", "cmd/keyd", "internal/keyd", "scripts/check.sh"],
        intent:
          "Create the Go module github.com/dmarzzz/LunarLLMGateway (go.mod at repo root) and cmd/keyd + " +
          "internal/keyd. keyd is what zkapi serverd's direct key mode talks to instead of OpenRouter, and what " +
          "clients send inference to. Implement EXACTLY the contract in docs/VERIFIER_SPEC.md §2.3 and §2.4 " +
          "(and the code it cites in third_party/zkapi/crates/zkapi-serverd/src/openrouter.rs and the mock " +
          "provider in third_party/zkapi/scripts/v2-acceptance.mjs): management routes under /v1/keys " +
          "(create echoing name/limit/expires_at/include_byok_in_limit exactly, get with usage/byok_usage/" +
          "disabled, patch disabled, delete with 404 tolerated, list with offset) authenticated by a " +
          "management bearer key compared in constant time; inference routes /v1/chat/completions (stream " +
          "and non-stream, SSE passed through without buffering) and /v1/models authenticated by the issued " +
          "keys; the model-policy routes clientd reads (/chat/model-tickets, /chat/pinned-models, models list " +
          "shape) so our deployment's issuer URL can point at keyd. Metering: a per-model price table " +
          "(USD per 1M input/output tokens) from a JSON config; usage from the upstream's `usage` (request " +
          "stream_options.include_usage for streams); before forwarding, RESERVE the worst-case cost " +
          "(prompt estimate + max_tokens, capped by a configured default) against the key's remaining limit " +
          "and reject with the same status OpenRouter uses when it would be exceeded; settle to actual after; " +
          "concurrency-safe per key; expired or disabled keys rejected. Keys: random 32 bytes, stored only as " +
          "sha256 hash; state persisted atomically to a file under a configured state dir. NEVER log prompts, " +
          "completions or full keys (log hash prefixes and sizes only). Upstream: any OpenAI-compatible base " +
          "URL (prototype: Ollama at http://127.0.0.1:11434/v1 on orbital-one, models qwen2.5:7b and any other " +
          "already pulled; do not pull large new models without need). Write scripts/check.sh (gofmt -l empty, " +
          "go vet, go test -race ./...). Thorough tests with httptest fakes: contract shapes, limit races with " +
          "concurrent streams, rounding, expiry, disabled, auth failures, no-prompt-in-logs.",
        acceptance: [
          "go build/vet/test -race pass on orbital-one via scripts/check.sh",
          "management API responses match docs/VERIFIER_SPEC.md §2.4 field-for-field (test asserts them)",
          "concurrent streaming requests cannot push a key's usage past its limit (test)",
          "a live smoke against Ollama on orbital-one: create key -> chat completion -> usage > 0 -> delete",
          "no prompt or completion text appears in keyd logs (test with a canary string)",
        ],
        checks: [
          { id: "check", command: sh(`${OB} 'bash scripts/check.sh'`), label: "gofmt+vet+test -race" },
          { id: "smoke", command: sh(`${OB} 'go run ./cmd/keyd --help >/dev/null 2>&1 || go build ./cmd/keyd'`), label: "keyd builds" },
        ],
      },
      {
        id: "g1b-fork-custom-network",
        title: "zkapi fork: custom-network manifest + manifest-driven key-source requirement (option B)",
        owns: ["third_party/zkapi"],
        intent:
          "In third_party/zkapi on branch `lunar`, implement option B from docs/VERIFIER_SPEC.md §3-§5 with the " +
          "smallest diffs: (1) zkapi-clientd accepts a custom deployment manifest via ZKAPI_DEPLOYMENT_MANIFEST " +
          "env or --deployment-manifest flag (and a matching network name, e.g. `custom`; also let an existing " +
          "`--network sepolia|mainnet` resolve to the custom manifest when the env var is set, so stock " +
          "lunarproxy, which always passes --network, works unmodified); (2) the manifest supplies the " +
          "inference base URL and issuer URL; (3) whether OA org keys are required follows the manifest's " +
          "privacy_mode.ephemeral_key_source (patches P1-P4: clientd companion.go:106,125, client.go:400, the " +
          "companion lease guard service.rs:1153 and anything else the spec lists); (4) the companion/walletd " +
          "accepts the same custom manifest. OA's embedded mainnet/sepolia manifests MUST behave exactly as " +
          "before (still require OA keys). Allow https endpoints signed by a CA in SSL_CERT_FILE (standard Go/" +
          "Rust trust-store env) so the prototype's local CA works; do NOT add plain-http endpoints. Add Go and " +
          "Rust tests: custom manifest loads, OA manifests unchanged and still enforce OA keys, a custom " +
          "manifest without OA key source accepts direct keys. Build with the repo's own toolchain on " +
          "orbital-one. Commit on branch lunar with clear messages, then commit the submodule pointer in the " +
          "parent repo.",
        acceptance: [
          "clientd and companion load a custom manifest from ZKAPI_DEPLOYMENT_MANIFEST / --deployment-manifest",
          "embedded OA mainnet/sepolia behaviour unchanged (tests)",
          "custom manifest with a non-OA key source accepts direct-mode leases (tests)",
          "go test ./... in zkapi-clientd and cargo test for the companion pass on orbital-one",
          "diff stays small and focused (git diff --stat on lunar vs cb8c379)",
        ],
        checks: [
          { id: "go-test", command: sh(`${OB} 'cd third_party/zkapi/zkapi-clientd && go vet ./... && go test ./...'`), label: "clientd tests" },
          { id: "cargo-test", command: sh(`${OB} 'cd third_party/zkapi && cargo test --locked -p zkapi-companion'`), label: "companion tests" },
          { id: "diffstat", command: sh(`cd ${ROOT}/third_party/zkapi && git diff --stat cb8c379..lunar | tail -1`), label: "fork diff size" },
        ],
      },
      {
        id: "g1c-attest",
        title: "attest service (mock + dstack backends) and the lunar-verify client tool",
        owns: ["cmd/attest", "internal/attest", "cmd/lunar-verify"],
        intent:
          "Write cmd/attest + internal/attest: GET /attestation?nonce=<hex> returns JSON evidence whose " +
          "report_data = sha256(JCS{manifest_sha256, tls_spki_sha256 or onion_pubkey_sha256, nonce}). Two " +
          "backends behind one interface: `mock` (prototype on orbital-one: a clearly-labelled fake quote " +
          "signed with a local ed25519 key, so the whole verification path is exercised) and `dstack` (Phala: " +
          "POST http://dstack/v1/Attest over /var/run/dstack.sock with report_data, return quote, event_log, " +
          "app_compose; see https://docs.phala.com/phala-cloud/attestation/verify-your-application.md). Write " +
          "cmd/lunar-verify: fetches /attestation with a fresh nonce, checks report_data binding, the manifest " +
          "hash against a local manifest file, and the endpoint's TLS SPKI; for mock it verifies the mock " +
          "signature and prints MOCK loudly; for dstack it verifies the quote via the documented " +
          "dstack-verifier HTTP API if configured, otherwise prints the compose hash and the exact manual " +
          "verification steps. go.mod is owned by g1a: if it does not exist yet, create cmd/attest inside the " +
          "same module path github.com/dmarzzz/LunarLLMGateway (coordinate by only adding a go.mod if missing " +
          "and never committing go.mod/go.sum; g1a commits them). Tests for binding, nonce freshness and " +
          "tamper detection.",
        acceptance: [
          "go test ./cmd/attest/... ./internal/attest/... ./cmd/lunar-verify/... pass on orbital-one",
          "tampering with the manifest, nonce or TLS key makes lunar-verify fail (tests)",
          "mock evidence is unmistakably labelled as mock in output",
        ],
        checks: [
          { id: "test", command: sh(`${OB} 'test -f go.mod && go test ./cmd/attest/... ./internal/attest/... ./cmd/lunar-verify/...'`), label: "attest tests" },
        ],
      },
    ],
  },

  // ─────────────────────────────────────────────── Stage 2: the box
  {
    name: "2 · chain + operator stack",
    parallel: false,
    goals: [
      {
        id: "g2a-chain",
        title: "Local chain, local CA, contract deployment and our custom manifest",
        owns: ["scripts/local-ca.sh", "scripts/chain-up.sh", "scripts/chain-down.sh", "deploy/local"],
        intent:
          "On orbital-one, under run/: scripts/local-ca.sh makes a local CA and leaf certs (for 127.0.0.1, " +
          "localhost and later the onion name) with openssl. scripts/chain-up.sh starts anvil (user process, " +
          "pidfile in run/, port in 18700-18799, a non-OA chain id), deploys the zkAPI contracts with the dev " +
          "proving setup exactly as third_party/zkapi/docs/deployment.md describes (Deploy.s.sol, " +
          "expected-codehashes.mjs --finalize, deployment-profile.mjs), generates fresh state/clear seeds and " +
          "operator keys into run/ (0600), and writes run/deploy/lunar.json: a custom deployment manifest in " +
          "the format our fork (g1b) accepts, with https endpoints on the local CA, issuer + inference base " +
          "pointing at keyd, and privacy_mode.ephemeral_key_source set to direct keys. scripts/chain-down.sh " +
          "stops anvil. Templates and non-secret config go in deploy/local/. Idempotent: re-running reuses the " +
          "existing chain unless --fresh.",
        acceptance: [
          "scripts/chain-up.sh --fresh exits 0 and the vault code is at the deployed address (cast code)",
          "run/deploy/lunar.json validates with our clientd (e.g. a config/status command that loads it)",
          "secrets only under run/ with mode 0600; nothing secret in git",
        ],
        checks: [
          { id: "chain", command: sh(`${OB} 'bash scripts/chain-up.sh --fresh'`), label: "chain-up --fresh" },
          { id: "secrets", command: sh(`cd ${ROOT} && ! git grep -nI -E 'PRIVATE_KEY=0x[0-9a-fA-F]{64}|BEGIN (EC |)PRIVATE KEY' -- . ':!third_party'`), label: "no secrets committed" },
        ],
      },
      {
        id: "g2b-stack",
        title: "Operator stack up/down/status: serverd (direct key mode -> keyd), indexer, challenger+signer, gateway, keyd, attest, TLS edge",
        owns: ["scripts/stack-up.sh", "scripts/stack-down.sh", "scripts/stack-status.sh", "cmd/edge", "deploy/local"],
        intent:
          "Bring up the whole operator box on orbital-one as user processes with pidfiles and logs under " +
          "run/: keyd (upstream Ollama, price table in deploy/local), zkapi serverd in direct key mode with " +
          "--openrouter-api-base pointed at keyd and the management key from run/, indexer, challenger with its " +
          "signer sidecar, the static gateway content (/config.json, /proofs/*), attest (mock backend), and " +
          "cmd/edge: a small Go TLS reverse proxy (local CA cert) that exposes every public endpoint on one " +
          "host:port with path routing matching the manifest. Order and readiness exactly as " +
          "third_party/zkapi/docs/deployment.md and docker/aws/compose.yml describe (challenger healthy before " +
          "deposits). Logs: no prompt bodies anywhere. scripts/stack-status.sh prints each component's health; " +
          "stack-down.sh stops only our pids. Never touch processes outside run/ pidfiles.",
        acceptance: [
          "scripts/stack-up.sh exits 0 after chain-up; stack-status.sh shows every component healthy",
          "https GET of the manifest's server config.json and keyd /v1/models via the edge succeed with the local CA",
          "stack-down.sh leaves no stray processes (pgrep against run/ pidfiles)",
        ],
        checks: [
          { id: "up", command: sh(`${OB} 'bash scripts/chain-up.sh && bash scripts/stack-up.sh && bash scripts/stack-status.sh'`), label: "stack up + healthy" },
          { id: "down-up", command: sh(`${OB} 'bash scripts/stack-down.sh && bash scripts/stack-up.sh && bash scripts/stack-status.sh'`), label: "restartable" },
        ],
      },
    ],
  },

  // ─────────────────────────────────────────────── Stage 3: end to end
  {
    name: "3 · end to end",
    parallel: false,
    goals: [
      {
        id: "g3a-e2e",
        title: "e2e: stock lunarproxy + our clientd pays our vault and chats with our model",
        owns: ["scripts/e2e.sh", "scripts/lib", "tests/e2e"],
        intent:
          "scripts/e2e.sh is THE gate. From scratch on orbital-one: chain-up --fresh, stack-up, then a user " +
          "side under run/e2e/: build stock lunarproxy from github.com/vbuterin/lunarproxy main (clone into " +
          "run/e2e/lunarproxy; do not modify it), create a zkapi profile with OUR clientd build against " +
          "run/deploy/lunar.json (env file with ZKAPI_DEPLOYMENT_MANIFEST and SSL_CERT_FILE passed via " +
          "lunarproxy --env-file), fund it from an anvil account and deposit, start lunarproxy (zkapi mode, " +
          "transport direct for this test), and send a chat completion with a unique canary string. Assert: " +
          "the reply comes from our model; keyd recorded usage on the issued key; serverd settled the charge " +
          "and the user's private balance dropped by exactly the settled amount (within the documented " +
          "rounding); a request whose worst case exceeds the lease cap is refused cleanly; a streamed request " +
          "works; the canary string appears in NO file under run/ except the e2e client's own transcript, if " +
          "any (prove the operator side does not log prompts). Print a compact summary table. Non-zero exit on " +
          "any failure. Also run a withdrawal/exit drill if the CLI supports it on the local chain.",
        acceptance: [
          "bash scripts/e2e.sh exits 0 on orbital-one from a fresh chain",
          "assertions cover reply, keyd usage, settlement and balance delta, cap refusal, streaming, no-prompt-logging",
          "lunarproxy is the unmodified upstream main",
        ],
        checks: [
          { id: "e2e", command: sh(`${OB} 'bash scripts/e2e.sh'`), label: "full e2e" },
          { id: "e2e-again", command: sh(`OB_NOSYNC=1 ${OB} 'bash scripts/e2e.sh'`), label: "e2e repeatable" },
        ],
      },
      {
        id: "g3b-onion",
        title: "Onion service: reach the box over Tor, e2e over the Tor transport",
        owns: ["scripts/onion-up.sh", "scripts/onion-down.sh", "scripts/e2e-tor.sh", "deploy/local/torrc.tmpl"],
        intent:
          "Run a user-level Tor instance (/usr/sbin/tor, own DataDirectory and SocksPort under run/, never " +
          "the system tor config) with a HiddenServiceDir publishing the edge. Issue the edge a local-CA cert " +
          "for the .onion name and write run/deploy/lunar-onion.json (same deployment, onion https " +
          "endpoints). scripts/e2e-tor.sh repeats the e2e chat + payment with lunarproxy --transport tor " +
          "(through the box's system Tor at 127.0.0.1:9050 or our SocksPort) and the zkapi relay over Tor, " +
          "so nothing in the client path touches loopback. Feed the onion public key into attest so " +
          "lunar-verify binds it. Report timing: first request and follow-ups.",
        acceptance: [
          "onion-up.sh publishes a reachable .onion (curl --socks5-hostname over Tor gets the config.json)",
          "scripts/e2e-tor.sh exits 0 and prints first/follow-up request latency",
          "lunar-verify against the onion endpoint passes with the mock backend",
        ],
        checks: [
          { id: "e2e-tor", command: sh(`${OB} 'bash scripts/onion-up.sh && bash scripts/e2e-tor.sh'`), label: "e2e over Tor" },
        ],
      },
    ],
  },

  // ─────────────────────────────────────────────── Stage 4: ship shape
  {
    name: "4 · packaging + docs",
    parallel: true,
    goals: [
      {
        id: "g4a-phala-packaging",
        title: "Dockerfiles, Phala compose and runbook",
        owns: ["deploy/docker", "deploy/phala", ".github/workflows", "docs/PHALA.md"],
        intent:
          "Dockerfiles (multi-stage, linux/amd64, non-root, no secrets baked) for keyd, attest, edge, the " +
          "zkapi operator binaries and vLLM config; deploy/phala/compose.yml wiring them like stack-up.sh does " +
          "(vLLM instead of Ollama, attest with the dstack backend, TLS terminating inside the CVM, an onion " +
          "sidecar, secrets as encrypted env, images referenced by digest placeholders, `$$` escaping in " +
          "commands). A GitHub Actions workflow that builds and pushes images to GHCR on tag (do not trigger " +
          "it). docs/PHALA.md: the exact runbook with phala CLI 1.3.1 (deploy, env, verify on " +
          "trust.phala.com, lunar-verify, upgrade, teardown), costs (H200 $5.50/h, 24 h minimum upfront, CPU " +
          "CVM $0.06-0.23/h) and the gotchas from our September run (TLS ends in Phala's gateway on the default " +
          "URL; prune disk; billing continues after reservation end). The box has no docker access: validate " +
          "Dockerfiles with `docker buildx` only if available, otherwise with hadolint via a user-level " +
          "binary, and validate the compose YAML parses.",
        acceptance: [
          "compose.yml parses and references every service the local stack runs",
          "Dockerfiles lint clean (hadolint) or are built successfully",
          "docs/PHALA.md is a complete runbook a new operator could follow",
        ],
        checks: [
          { id: "compose-parses", command: sh(`cd ${ROOT} && python3 -c "import yaml,sys; yaml.safe_load(open('deploy/phala/compose.yml'))" && echo OK`), label: "compose parses" },
        ],
      },
      {
        id: "g4b-docs",
        title: "README, user guide, operator guide",
        owns: ["README.md", "docs/USING.md", "docs/OPERATING.md"],
        intent:
          "README.md: what LunarLLMGateway is (one paragraph + one worked example), the trust model in a " +
          "short table (who sees what; what users trust: TEE vendor, our compose, the dev proving setup with " +
          "its possible trapdoor, test money only), architecture diagram in text, quickstart links. " +
          "docs/USING.md: for a person who wants to use it: build our clientd from dmarzzz/zkapi@lunar, stock " +
          "lunarproxy, the env file, the lunarproxy config flags for the onion endpoint, funding, verifying " +
          "attestation with lunar-verify, withdrawing. docs/OPERATING.md: run the box (chain-up, stack-up, " +
          "onion-up, status, logs policy, rotating keys, upgrading the fork). Plain sentences, no hype, every " +
          "command copy-pasteable and actually present in the repo. Base it on what the other goals built " +
          "(read the scripts), not on intentions.",
        acceptance: [
          "every command in the docs exists in the repo (spot-check by the reviewer)",
          "trust model states the dev-setup trapdoor and test-money-only limit explicitly",
        ],
        checks: [
          { id: "docs-exist", command: sh(`cd ${ROOT} && test -s README.md && test -s docs/USING.md && test -s docs/OPERATING.md && echo OK`), label: "docs present" },
        ],
      },
    ],
  },
];

export const FINAL_REVIEW_PROMPT =
  "Review the ENTIRE LunarLLMGateway change set (repo root git log/diff since the scaffold commit, and " +
  "third_party/zkapi `git diff cb8c379..lunar`). Confirm: keyd's metering cannot be bypassed and matches " +
  "serverd's expectations; the fork's custom-network change leaves OpenAnonymity's mainnet/sepolia behaviour " +
  "unchanged; no prompts or secrets are logged or committed; scripts/e2e.sh and e2e-tor.sh genuinely assert " +
  "payment, settlement and replies (not stubs); the attestation binding is sound for the mock and wired for " +
  "dstack; docs match the code and state the trust limits (dev setup, test money). Approve only if you would " +
  "let other people use this on orbital-one today.";

export const DEPLOY = {
  host: "orbital-one",
  // Long-running user services on the box (pretend TEE).
  healthCmds: [
    sh(`${OB} 'bash scripts/stack-status.sh'`),
    sh(`OB_NOSYNC=1 ${OB} 'systemctl --user is-active lunargw-stack.service lunargw-onion.service'`),
    sh(`OB_NOSYNC=1 ${OB} 'bash scripts/e2e-tor.sh --against-running'`),
  ],
};
