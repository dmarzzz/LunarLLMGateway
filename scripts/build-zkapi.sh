#!/usr/bin/env bash
# build-zkapi.sh: build every zkAPI binary the operator stack and the client
# need from third_party/zkapi into run/bin/, and print their versions.
# Run from a Linux checkout or a tree copied by scripts/ob --sync.
# Idempotent: cargo and go rebuild only what changed. See docs/BUILD.md.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
Z=$ROOT/third_party/zkapi
BIN=$ROOT/run/bin
LOG=$ROOT/run/logs/build-zkapi.log
if [ "$(uname -s)" != Linux ]; then
  echo "build-zkapi.sh requires Linux" >&2
  exit 1
fi

log() { echo "[build-zkapi] $*" | tee -a "$LOG"; }

# Preflight.
[ -s "$Z/Cargo.toml" ] && [ -e "$Z/.git" ] \
  || { echo "missing fork; run git submodule update --init third_party/zkapi or scripts/ob --sync" >&2; exit 1; }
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

# Report the actual checkout, including local changes. Never reset the fork.
commit=$(git -C "$Z" rev-parse HEAD)
VERSION_STR=$(cat "$Z/VERSION")-${commit:0:12}
dirty=$(git -C "$Z" status --porcelain)
if [ -n "$dirty" ]; then
  commit=$commit-dirty
  VERSION_STR=$VERSION_STR-dirty
fi
log "fork: $commit"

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

timed "go clientd" bash -c "cd '$Z/zkapi-clientd' && CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags='-s -w -X main.version=$VERSION_STR' -o '$BIN/zkapi-clientd' ./cmd/zkapi-clientd"

RUST_BINS=(zkapi zkapi-indexerd zkapi-challenged zkapi-walletd)
for b in "${RUST_BINS[@]}"; do
  [ -x "$Z/target/release/$b" ] || { echo "missing build output: target/release/$b" >&2; exit 1; }
  install -m755 "$Z/target/release/$b" "$BIN/$b"
done
echo "ZKAPI_PROOF_SETUP_DIR=$Z/protocol/setup/v2-concession-dev" > "$ROOT/run/zkapi.env"

# Version report. The Rust binaries have no --version; VERSION + commit + sha256 identify them.
{
  echo "# zkapi binaries in run/bin, built $(date -u +%Y-%m-%dT%H:%M:%SZ)"
  echo "# source third_party/zkapi @ $commit, VERSION $(cat "$Z/VERSION"), features zkapi-proof/dev-setup"
  for b in "${RUST_BINS[@]}"; do
    v=$(timeout 5 "$BIN/$b" --version </dev/null 2>/dev/null | head -1 || true)
    echo "$b $(cat "$Z/VERSION") $commit $(sha256sum "$BIN/$b" | cut -d' ' -f1)${v:+ ($v)}"
  done
  echo "zkapi-clientd $VERSION_STR $commit $(sha256sum "$BIN/zkapi-clientd" | cut -d' ' -f1) ($("$BIN/zkapi-clientd" version))"
} > "$BIN/VERSIONS.txt"
cat "$BIN/VERSIONS.txt"
log "done"
