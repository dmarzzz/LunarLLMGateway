# Building zkAPI on orbital-one

This is the unmodified baseline: the fork `third_party/zkapi` (dmarzzz/zkapi,
branch `lunar`) at `cb8c379f4431161b2cf6be8b2a7466561836fa09`, built on
orbital-one, with its own acceptance suite passing. Measured on 2026-12-17.

## Box toolchain

| tool | version | where |
|---|---|---|
| host | Linux 6.18 aarch64, 96 cores, 30 GiB RAM | orbital-one |
| Rust | rustc 1.99.0, pinned by `third_party/zkapi/rust-toolchain.toml` (rustup) | `~/.cargo/bin` |
| Go | go1.26.11 linux/arm64 | `/usr/local/go/bin` |
| Node | v24.24.0, npm 11.21.3 | `~/.local/opt/node24/bin` |
| Foundry | **v1.5.1** (forge, anvil, cast), see Workarounds | `~/.foundry/bin` |
| C toolchain | system `cc` (no cmake or clang needed) | `/usr/bin` |

## Build: scripts/build-zkapi.sh

```sh
scripts/ob 'bash scripts/build-zkapi.sh'
```

The script runs only on Linux and is idempotent. It does the following steps:

1. Preflight. It checks that `cargo go node npm forge anvil git cc` are on PATH and that Node is 24 or newer. It logs `rustc --version` (run from the fork, so 1.99.0), `go version`, `node --version` and `forge --version`. It warns if forge is not v1.5.1. It creates `run/bin` and `run/logs`.
2. Box-only `.git` in `third_party/zkapi`. On the first run it does `git init`, `git remote add origin https://github.com/dmarzzz/zkapi.git`, `git fetch --depth 1 origin $ZKAPI_SHA` and `git reset $ZKAPI_SHA` (a mixed reset). If HEAD differs from `$ZKAPI_SHA` it fetches and resets again. It prints HEAD and warns if `git status --porcelain` is not empty. `ZKAPI_SHA` and `ZKAPI_REMOTE` can be overridden through the environment.
3. Operator. It builds like `docker/Dockerfile` with `ALLOW_DEV_SETUP=1`:
   `cargo build --locked --release --features zkapi-proof/dev-setup -p zkapi-cli -p zkapi-indexerd -p zkapi-serverd --bins`
   This produces `zkapi` (`serverd`, `db`, `signing-keys`, ...), `zkapi-indexerd` and `zkapi-challenged`.
4. walletd. It builds like `zkapi-clientd/scripts/build-native.sh` with `ALLOW_DEV_SETUP=1`:
   `cargo build --locked --release --features zkapi-proof/dev-setup -p zkapi-companion --bin zkapi-walletd`
5. clientd:
   `CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="-s -w -X main.version=$(cat VERSION)-<short sha>" -o run/bin/zkapi-clientd ./cmd/zkapi-clientd`
   It writes straight into `run/bin` and never into the fork tree.
6. Install. It runs `install -m755 target/release/{zkapi,zkapi-indexerd,zkapi-challenged,zkapi-walletd} run/bin/` and writes `ZKAPI_PROOF_SETUP_DIR=<fork>/protocol/setup/v2-concession-dev` to `run/zkapi.env`.
7. Version report. It writes `run/bin/VERSIONS.txt` (name, VERSION, commit, sha256) and prints it. `zkapi-clientd version` prints `zkapi-clientd 0.2.0-cb8c379`.

Durations are appended to `run/logs/build-zkapi.log`:

| step | cold | warm (second run) |
|---|---|---|
| box `.git` init + shallow fetch | ~2 s | skipped |
| cargo operator (`target/release`) | 93 s | 0 s |
| cargo walletd (`target/release`) | 57 s | 1 s |
| go clientd | 9 s | 0 s |
| whole script, including the ob rsync | 2 min 47 s | 6 s |

## Acceptance: npm run test:e2e:v2

```sh
scripts/ob 'cd third_party/zkapi && npm run test:e2e:v2'
# with a kept log:
scripts/ob 'set -o pipefail; cd third_party/zkapi && npm run test:e2e:v2 2>&1 | tee ~/LunarLLMGateway/run/logs/acceptance-$(date +%Y%m%dT%H%M%S).log'
```

This is upstream `scripts/run-v2-acceptance.sh` (docs/v2-acceptance.md in the fork), unmodified.

| phase | duration |
|---|---|
| harness unit tests (`node --test`) | 2 s |
| `npm ci` in docker/aws/signer | a few s |
| cargo drill build into `target/acceptance` (adversary + dev-setup), cold | 1 min 38 s |
| `forge build` of protocol/contracts and demo/contracts, cold (via_ir) | ~4 min |
| scenarios (`elapsed_wall_seconds`) | 1861 s (31 min) |
| whole command, warm cargo, cold forge | 2141 s (35.7 min) |

Result: `PASS: 34 scenarios.` with exit 0. `result.json` contains `passed: true`, `source_commit: cb8c379f4431161b2cf6be8b2a7466561836fa09` and `source_dirty: false`. `source_dirty` is informational only: the harness just asserts that its `git` calls exit 0.

Evidence goes to `third_party/zkapi/.zkapi/acceptance/<ts>/` (result.json, scenarios.json, gas.json, manifests, service logs). The next `scripts/ob` sync deletes it, so the green run is copied to `run/acceptance/2026-12-17T17-27-12.304Z-64eb532d/` with:

```sh
OB_NOSYNC=1 scripts/ob 'mkdir -p run/acceptance && cp -r third_party/zkapi/.zkapi/acceptance/* run/acceptance/'
```

Logs of every attempt are in `run/logs/acceptance-*.log`.

A second green run, on a warm cargo and forge cache, followed a 6 s warm `build-zkapi.sh` and took 35 min 34 s in all (`PASS: 34 scenarios.`, `passed: true`, `source_dirty: false`). Its evidence is in `run/acceptance/2026-12-17T18-43-30.924Z-c2a230cd/`.

A third green run, after a 7 s warm `build-zkapi.sh` (cargo 1 s, walletd 0 s, clientd 0 s), passed with `PASS: 34 scenarios.`, `passed: true`, `source_dirty: false` and `elapsed_wall_seconds` 1860. Its evidence is in `run/acceptance/2026-12-17T20-48-52.742Z-876c94d4/`. One caution: do not watch the harness with `pgrep -f v2-acceptance.mjs` in a loop launched through `scripts/ob`, because the loop's own command line matches and it never ends. Poll the harness pid with `kill -0` instead.

## Workarounds

- **Box-only `.git` in third_party/zkapi.** `scripts/ob` syncs with `--exclude .git` (on the Mac the submodule's `.git` is only a gitfile), so the box copy had no repository. The acceptance harness asserts that `git rev-parse HEAD` and `git status --porcelain` exit 0 (v2-acceptance.mjs ~3723-3738). `build-zkapi.sh` therefore creates a `.git` on the box: a shallow fetch of the public fork at `$ZKAPI_SHA`, then a mixed reset, which leaves the synced files untouched. Because the rsync excludes `.git`, its `--delete` keeps this directory across later syncs. The Mac submodule is never touched. As a result `source_dirty` is false whenever the Mac tree matches the pinned commit. Run `build-zkapi.sh` before the acceptance suite on a fresh box.
- **Foundry pinned to v1.5.1** (`foundryup --install v1.5.1`, user-level, in `~/.foundry`). The box had v1.10.1, and with it the acceptance failed twice, never in zkAPI code:
  1. forge 1.10.1's post-build lint (solar) fails on `demo/contracts` with "expected base class or modifier, found abstract contract" at `Ownable(owner_)`, even though compilation succeeds. `[lint] lint_on_build = false` in `~/.foundry/foundry.toml` got past it, but that change was reverted once the pin made it unnecessary.
  2. anvil 1.10.1 defaults to the Amsterdam hardfork (EIP-8037 state-gas pricing), so `Deploy.s.sol` reverted with `PAYMASTER_GAS_SCHEDULE does not match the RPC gas schedule`. The harness launches anvil without `--hardfork`, deploys with the Original schedule (0), and passes no environment through to change either.
  Upstream's `lifecycle-acceptance` CI job pins Foundry `v1.5.1` (`.github/workflows/ci.yml:526-530`), and with it both problems disappear. To go back to the newer version: `foundryup --use v1.10.1`. Both versions stay installed.
- **Signer sidecar node_modules and evidence are wiped on sync.** `docker/aws/signer/node_modules` and `.zkapi/` are not excluded by `scripts/ob`, so every sync deletes them. The harness reinstalls the sidecar with `npm ci` on each run, so `build-zkapi.sh` does not install it. Evidence worth keeping must be copied to `run/` with `OB_NOSYNC=1`.
- **Separate target dirs.** `build-zkapi.sh` builds into `target/release` (operator and walletd with dev-setup, no adversary feature). The harness builds its drill binaries into `target/acceptance` (with `zkapi-cli/adversary`). Neither overwrites the other, and `scripts/ob` excludes `third_party/zkapi/target`, so both survive syncs (about 0.8 GB each).
- **No `--version` on the Rust binaries.** `zkapi --version` and the daemons' equivalents do not exist. Versions are identified by `VERSION` (0.2.0), the source commit and the sha256 in `run/bin/VERSIONS.txt`. Only clientd embeds a version string.
- No sudo was needed: no cmake, clang or system packages beyond what the box already had.
