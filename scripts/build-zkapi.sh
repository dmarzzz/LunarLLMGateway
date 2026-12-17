#!/usr/bin/env bash
# build-zkapi.sh: build every zkAPI binary the operator stack and the client
# need from third_party/zkapi into run/bin/, and print their versions.
# Runs on orbital-one only (scripts/ob 'bash scripts/build-zkapi.sh').
# Idempotent: cargo and go rebuild only what changed. See docs/BUILD.md.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
Z=$ROOT/third_party/zkapi
BIN=$ROOT/run/bin
LOG=$ROOT/run/logs/build-zkapi.log
ZKAPI_SHA=${ZKAPI_SHA:-cb8c379f4431161b2cf6be8b2a7466561836fa09}
ZKAPI_REMOTE=${ZKAPI_REMOTE:-https://github.com/dmarzzz/zkapi.git}

if [ "$(uname -s)" != Linux ]; then
  echo "build-zkapi.sh runs on orbital-one only (use scripts/ob 'bash scripts/build-zkapi.sh')" >&2
  exit 1
fi

log() { echo "[build-zkapi] $*" | tee -a "$LOG"; }

# Preflight.
for t in cargo go node npm forge anvil git cc; do
  command -v "$t" >/dev/null 2>&1 || { echo "missing on PATH: $t" >&2; exit 1; }
done
node -e 'if (Number(process.versions.node.split(".")[0]) < 24) { console.error("Node 24 or newer is required"); process.exit(1); }'
mkdir -p "$BIN" "$ROOT/run/logs"
log "start $(date -u +%Y-%m-%dT%H:%M:%SZ)"
log "rustc: $(cd "$Z" && rustc --version)"
log "go:    $(go version)"
log "node:  $(node --version)"
log "forge: $(forge --version | head -1)"
# Upstream's lifecycle-acceptance CI job pins Foundry v1.5.1; newer anvil
# defaults to Amsterdam gas pricing and Deploy.s.sol's probe rejects it.
case "$(forge --version | head -1)" in
  *1.5.1*) ;;
  *) log "WARNING: npm run test:e2e:v2 needs Foundry v1.5.1 (foundryup --install v1.5.1); see docs/BUILD.md" ;;
esac

# Box-only git checkout. scripts/ob syncs without .git, but the acceptance
# harness requires `git rev-parse` and `git status` to succeed in the fork.
# A mixed reset leaves the rsynced files as they are; rsync's --exclude .git
# keeps this .git across later syncs.
if [ ! -e "$Z/.git" ]; then
  log "initialising box-only .git at $ZKAPI_SHA"
  git -C "$Z" init -q
  git -C "$Z" remote add origin "$ZKAPI_REMOTE"
fi
git -C "$Z" config user.name dmarzzz
git -C "$Z" config user.email 22778355+dmarzzz@users.noreply.github.com
if [ "$(git -C "$Z" rev-parse -q --verify HEAD 2>/dev/null || true)" != "$ZKAPI_SHA" ]; then
  log "fetching $ZKAPI_SHA from $ZKAPI_REMOTE"
  git -C "$Z" fetch -q --depth 1 origin "$ZKAPI_SHA"
  git -C "$Z" reset -q "$ZKAPI_SHA"
fi
log "fork HEAD: $(git -C "$Z" rev-parse HEAD)"
dirty=$(git -C "$Z" status --porcelain | head)
if [ -n "$dirty" ]; then
  log "WARNING: fork tree differs from $ZKAPI_SHA (Mac tree drifted?):"
  echo "$dirty" | tee -a "$LOG"
fi

timed() {
  local name=$1; shift
  local t0; t0=$(date +%s)
  "$@"
  log "$name: $(( $(date +%s) - t0 ))s"
}

# Operator: zkapi (serverd, db, signing-keys, ...), zkapi-indexerd,
# zkapi-challenged, as docker/Dockerfile builds them with ALLOW_DEV_SETUP=1.
timed "cargo operator" bash -c "cd '$Z' && cargo build --locked --release --features zkapi-proof/dev-setup -p zkapi-cli -p zkapi-indexerd -p zkapi-serverd --bins"
# Client companion, as zkapi-clientd/scripts/build-native.sh with ALLOW_DEV_SETUP=1.
timed "cargo walletd" bash -c "cd '$Z' && cargo build --locked --release --features zkapi-proof/dev-setup -p zkapi-companion --bin zkapi-walletd"

VERSION_STR=$(cat "$Z/VERSION")-$(git -C "$Z" rev-parse --short HEAD)
timed "go clientd" bash -c "cd '$Z/zkapi-clientd' && CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags='-s -w -X main.version=$VERSION_STR' -o '$BIN/zkapi-clientd' ./cmd/zkapi-clientd"

RUST_BINS=(zkapi zkapi-indexerd zkapi-challenged zkapi-walletd)
for b in "${RUST_BINS[@]}"; do
  [ -x "$Z/target/release/$b" ] || { echo "missing build output: target/release/$b" >&2; exit 1; }
  install -m755 "$Z/target/release/$b" "$BIN/$b"
done
echo "ZKAPI_PROOF_SETUP_DIR=$Z/protocol/setup/v2-concession-dev" > "$ROOT/run/zkapi.env"

echo "note: signer sidecar deps (docker/aws/signer/node_modules) are not installed here;" \
  "npm run test:e2e:v2 installs them and every ob sync wipes them."

# Version report. The Rust binaries have no --version; VERSION + commit + sha256 identify them.
commit=$(git -C "$Z" rev-parse HEAD)
{
  echo "# zkapi binaries in run/bin, built $(date -u +%Y-%m-%dT%H:%M:%SZ)"
  echo "# source $ZKAPI_REMOTE @ $commit, VERSION $(cat "$Z/VERSION"), features zkapi-proof/dev-setup"
  for b in "${RUST_BINS[@]}"; do
    v=$(timeout 5 "$BIN/$b" --version </dev/null 2>/dev/null | head -1 || true)
    echo "$b $(cat "$Z/VERSION") $commit $(sha256sum "$BIN/$b" | cut -d' ' -f1)${v:+ ($v)}"
  done
  echo "zkapi-clientd $VERSION_STR $commit $(sha256sum "$BIN/zkapi-clientd" | cut -d' ' -f1) ($("$BIN/zkapi-clientd" version))"
} > "$BIN/VERSIONS.txt"
cat "$BIN/VERSIONS.txt"
log "done"
