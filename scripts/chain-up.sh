#!/usr/bin/env bash
# chain-up.sh [--fresh]: the local prototype chain on Linux.
#   - local CA and TLS leaf (scripts/local-ca.sh, run/ca/)
#   - anvil on 127.0.0.1:$ANVIL_PORT, chain $CHAIN_ID (deploy/local/chain.env),
#     state in run/chain/anvil-state.json, PID in run/anvil.pid
#   - fresh state/clearance seeds and an operator key (run/secrets/, 0600)
#   - a mock ETH/USD feed and the zkAPI contracts with the dev proving setup,
#     as third_party/zkapi/docs/deployment.md describes (Deploy.s.sol,
#     expected-codehashes.mjs --finalize, deployment-profile.mjs)
#   - run/deploy/lunar.json: our custom clientd manifest (https endpoints on the
#     local CA, keyd as issuer and inference base, direct ephemeral keys), and
#     run/deploy/trusted.json for serverd, the indexer and the challenger.
# Idempotent: without --fresh an existing valid deployment is reused (anvil is
# restarted from its state file when it is down) and nothing is rewritten.
# Only --fresh may erase chain state, vault keys and the settlement database.
# A failed probe or incomplete state stops a normal start.
# Run bash scripts/chain-up.sh to start or recover the local deployment.
set -euo pipefail
umask 077

ROOT=$(cd "$(dirname "$0")/.." && pwd)
Z=$ROOT/third_party/zkapi
RUN=$ROOT/run
BIN=$RUN/bin
PIDFILE=$RUN/anvil.pid
STATE=$RUN/chain/anvil-state.json
SECRETS=$RUN/secrets
DEPLOY=$RUN/deploy
FOUNDRY=$RUN/foundry
LOG=$RUN/logs/anvil.log
DEMO_OUT=$Z/.demo/lunar-deployment.json

fresh=0
for arg in "$@"; do
  case "$arg" in
    --fresh) fresh=1 ;;
    -h|--help) sed -n '2,17p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "usage: chain-up.sh [--fresh]" >&2; exit 2 ;;
  esac
done

if [ "$(uname -s)" != Linux ]; then
  echo "chain-up.sh requires Linux" >&2
  exit 1
fi

# shellcheck source=../deploy/local/chain.env
source "$ROOT/deploy/local/chain.env"
RPC=http://127.0.0.1:$ANVIL_PORT
# shellcheck source=../deploy/local/chain-state.lib.sh
source "$ROOT/deploy/local/chain-state.lib.sh"

log() { echo "[chain-up] $*"; }
die() { echo "[chain-up] error: $*" >&2; exit 1; }

# Preflight.
for t in anvil forge cast node openssl go; do
  command -v "$t" >/dev/null 2>&1 || die "missing on PATH: $t"
done
for b in zkapi zkapi-clientd; do
  [ -x "$BIN/$b" ] || die "missing $BIN/$b (run bash scripts/build-zkapi.sh)"
done
"$BIN/zkapi-clientd" --help 2>&1 | grep -- --deployment-manifest >/dev/null \
  || die "$BIN/zkapi-clientd predates --deployment-manifest (run bash scripts/build-zkapi.sh)"
mkdir -p "$RUN/chain" "$SECRETS" "$DEPLOY" "$RUN/logs" "$FOUNDRY" "$RUN/tmp"
chmod 700 "$SECRETS"

# json FILE EXPR: evaluate EXPR on the parsed JSON file bound to `j`.
json() { node -e 'const j = JSON.parse(require("fs").readFileSync(process.argv[1], "utf8")); const v = (0, eval)("(j) => " + process.argv[2])(j); if (v === undefined || v === null) process.exit(1); console.log(v);' "$1" "$2"; }

anvil_alive() {
  local pid
  [ -f "$PIDFILE" ] || return 1
  pid=$(tr -dc '0-9' < "$PIDFILE")
  [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null && [ "$(cat "/proc/$pid/comm" 2>/dev/null)" = anvil ]
}

# A deployment is valid when the chain answers with our chain ID and the vault
# named by run/deploy/lunar.json has code.
deployment_valid() {
  local id addr code
  id=$(cast chain-id --rpc-url "$RPC" 2>/dev/null) || return 1
  [ "$id" = "$CHAIN_ID" ] || return 1
  [ -s "$DEPLOY/lunar.json" ] || return 1
  addr=$(json "$DEPLOY/lunar.json" 'j.contract_address' 2>/dev/null) || return 1
  code=$(cast code "$addr" --rpc-url "$RPC" 2>/dev/null) || return 1
  [ -n "$code" ] && [ "$code" != 0x ]
}

start_anvil() {
  log "starting anvil on $RPC (chain $CHAIN_ID)"
  # The mnemonic is the public anvil test mnemonic (deploy/local/chain.env).
  setsid nohup anvil --host 127.0.0.1 --port "$ANVIL_PORT" --chain-id "$CHAIN_ID" \
    --state "$STATE" --state-interval 10 --mnemonic "$ANVIL_MNEMONIC" \
    --block-time "$ANVIL_BLOCK_TIME" --slots-in-an-epoch "$ANVIL_SLOTS_IN_EPOCH" \
    </dev/null >>"$LOG" 2>&1 &
  echo "$!" > "$PIDFILE"
  for _ in $(seq 150); do
    if [ "$(cast chain-id --rpc-url "$RPC" 2>/dev/null)" = "$CHAIN_ID" ]; then
      anvil_alive || die "anvil answered but PID $(cat "$PIDFILE") is not anvil; see $LOG"
      return 0
    fi
    kill -0 "$(cat "$PIDFILE")" 2>/dev/null || die "anvil exited; see $LOG"
    sleep 0.2
  done
  die "anvil did not answer on $RPC within 30s; see $LOG"
}

summary() {
  log "rpc:      $RPC (chain $(cast chain-id --rpc-url "$RPC"))"
  log "vault:    $(json "$DEPLOY/lunar.json" 'j.contract_address')"
  log "manifest: $DEPLOY/lunar.json"
  log "trusted:  $DEPLOY/trusted.json"
}

# Only an explicit reset may destroy the vault or its settlement records.
ZK=$RUN/zkapi
if [ "$fresh" = 1 ]; then
  if systemctl --user is-active --quiet lunargw-stack.service lunargw-onion.service 2>/dev/null; then
    die "stop the gateway services before --fresh"
  fi
  bash "$ROOT/scripts/stack-down.sh"
  bash "$ROOT/scripts/chain-down.sh"
  rm -f "$STATE" "$STATE.good" "$STATE.good.tmp" "$STATE.broken" \
    "$SECRETS/zkapi.env" "$SECRETS/operator.env" "$DEMO_OUT" "$DEMO_OUT.pending"
  rm -f "$ZK"/{deployment.sha,challenger.sender,server.db,server.db-*,indexer.cursor*,challenges.json*}
  rm -rf "${DEPLOY:?}"/* "$FOUNDRY/broadcast" "$FOUNDRY/mock" "$FOUNDRY/cache"
elif [ -e "$PIDFILE" ] || [ -e "$STATE" ] || [ -e "$SECRETS/zkapi.env" ] || [ -e "$SECRETS/operator.env" ] \
  || compgen -G "$DEPLOY/*" >/dev/null || compgen -G "$ZK/*" >/dev/null; then
  for f in "$DEPLOY/lunar.json" "$DEPLOY/trusted.json" "$SECRETS/zkapi.env" "$SECRETS/operator.env"; do
    [ -s "$f" ] || die "existing deployment is missing $f; restore it or explicitly reset with --fresh"
  done
  if ! anvil_alive; then
    if chain_state_restore "$STATE"; then
      log "warning: $STATE was empty or cut short (power loss?); restored the last complete copy, blocks after it are lost"
    fi
    [ -s "$STATE" ] || die "cannot restart without $STATE; restore it or explicitly reset with --fresh"
    start_anvil
  fi
  deployment_valid || die "cannot verify the existing vault; check anvil and the manifest before retrying"
  bash "$ROOT/scripts/local-ca.sh"
  summary
  exit 0
fi

bash "$ROOT/scripts/local-ca.sh"
start_anvil

# Secrets. The seeds are never on argv; zkapi reads them from its environment.
if [ ! -s "$SECRETS/zkapi.env" ]; then
  state_seed=$(printf '0x%s' "$(openssl rand -hex 31)")
  clear_seed=$(printf '0x%s' "$(openssl rand -hex 31)")
  [ "$state_seed" != "$clear_seed" ] || die "state and clearance seeds collided"
  printf 'ZKAPI_STATE_SEED=%s\nZKAPI_CLEAR_SEED=%s\n' "$state_seed" "$clear_seed" > "$SECRETS/zkapi.env"
  unset state_seed clear_seed
fi
# The deployer is anvil's account 0 of the public mnemonic (a published test key).
DEPLOYER=$(cast wallet address --mnemonic "$ANVIL_MNEMONIC" --mnemonic-index 0)
DEPLOYER_KEY=$(cast wallet private-key "$ANVIL_MNEMONIC" 0)
# The operator key is fresh; it signs the operator services' transactions.
cast wallet new --json > "$SECRETS/operator.json"
OPERATOR=$(json "$SECRETS/operator.json" 'j[0].address')
{
  printf 'OPERATOR_ADDRESS=%s\n' "$OPERATOR"
  printf 'OPERATOR_PRIVATE_KEY=%s\n' "$(json "$SECRETS/operator.json" 'j[0].private_key')"
} > "$SECRETS/operator.env"
rm -f "$SECRETS/operator.json"
cast rpc anvil_setBalance "$OPERATOR" 0x56bc75e2d63100000 --rpc-url "$RPC" >/dev/null # 100 ETH
chmod 600 "$SECRETS"/*

# Vault signing keys (public halves only).
# shellcheck source=/dev/null
(set -a; . "$SECRETS/zkapi.env"; set +a; "$BIN/zkapi" signing-keys) > "$DEPLOY/signing-keys.json"
STATE_SIGNING_KEY_X=$(json "$DEPLOY/signing-keys.json" 'j.state_signing_key.x')
STATE_SIGNING_KEY_Y=$(json "$DEPLOY/signing-keys.json" 'j.state_signing_key.y')
CLEARANCE_SIGNING_KEY_X=$(json "$DEPLOY/signing-keys.json" 'j.clearance_signing_key.x')
CLEARANCE_SIGNING_KEY_Y=$(json "$DEPLOY/signing-keys.json" 'j.clearance_signing_key.y')

# Mock ETH/USD feed, sent from the unlocked account 0 (no key on argv).
# --constructor-args is variadic, so it goes last.
log "deploying MockPriceFeed"
FOUNDRY_OUT=$FOUNDRY/mock/out FOUNDRY_CACHE_PATH=$FOUNDRY/mock/cache \
  forge create --root "$ROOT/deploy/local" contracts/MockPriceFeed.sol:MockPriceFeed \
  --rpc-url "$RPC" --unlocked --from "$DEPLOYER" --broadcast --json \
  --constructor-args "$PRICE_FEED_ANSWER" > "$FOUNDRY/mock-create.json"
PRICE_FEED=$(json "$FOUNDRY/mock-create.json" 'j.deployedTo')
printf '%s\n' "$PRICE_FEED" > "$DEPLOY/price-feed.addr"
[ "$(cast call "$PRICE_FEED" 'decimals()(uint8)' --rpc-url "$RPC")" = 8 ] || die "MockPriceFeed decimals is not 8"

# The zkAPI contracts (Deploy.s.sol), dev setup, no paymaster. The deployer key
# reaches forge through its environment only. Deploy.s.sol reads the Poseidon
# runtime from "out/" relative to demo/contracts, so the artifacts and their
# cache stay in the fork's (gitignored) demo/contracts/{out,cache}, where every
# ob sync wipes both together; the broadcast log goes under run/.
#
# OWNER and TREASURY are the fresh operator address. Deploy.s.sol would default
# to published test accounts, and anyone can sign for those and send it through
# the public RPC: pause() stops deposits, setTreasury() moves the payouts.
log "deploying the zkAPI contracts (Deploy.s.sol)"
mkdir -p "$Z/.demo"
(
  cd "$Z/demo/contracts"
  export PRIVATE_KEY=$DEPLOYER_KEY OUTPUT_PATH=$DEMO_OUT CHAIN_ID GASLESS \
    STATE_SIGNING_KEY_X STATE_SIGNING_KEY_Y CLEARANCE_SIGNING_KEY_X CLEARANCE_SIGNING_KEY_Y \
    REQUEST_CHARGE_CAP MIN_DEPOSIT CHALLENGE_PERIOD_SECONDS NOTE_TTL_SECONDS MAX_PAUSE_DURATION_SECONDS \
    FOUNDRY_BROADCAST=$FOUNDRY/broadcast OWNER=$OPERATOR TREASURY=$OPERATOR
  # forge script compiles only its own imports; the Poseidon runtime artifact
  # it deploys from comes from the full build.
  forge build
  forge script script/Deploy.s.sol --rpc-url "$RPC" --broadcast
) > "$RUN/logs/deploy.log" 2>&1 || { tail -n 40 "$RUN/logs/deploy.log" >&2; die "Deploy.s.sol failed; see run/logs/deploy.log"; }
unset DEPLOYER_KEY

log "finalizing the deployment manifest"
(
  cd "$Z"
  node scripts/expected-codehashes.mjs --artifacts "$Z/demo/contracts/out" \
    --deployment "$DEMO_OUT.pending" --rpc "$RPC" --finalize "$DEMO_OUT" \
    --broadcast-log "$FOUNDRY/broadcast/Deploy.s.sol/$CHAIN_ID/run-latest.json" --confirmations 1
) > "$RUN/logs/finalize.log" 2>&1 || { tail -n 40 "$RUN/logs/finalize.log" >&2; die "expected-codehashes.mjs --finalize failed"; }
cp "$DEMO_OUT" "$DEPLOY/deployment.json"
[ "$(json "$DEPLOY/deployment.json" 'j.deploymentStatus')" = deployed ] || die "deployment is not finalized"

# Profiles: trusted (operator services) and clientd (our custom manifest).
sed -e "s|__RPC_TLS_PORT__|$RPC_TLS_PORT|g" -e "s|__KEYD_TLS_PORT__|$KEYD_TLS_PORT|g" \
  -e "s|__SERVERD_TLS_PORT__|$SERVERD_TLS_PORT|g" -e "s|__PRICE_FEED__|$PRICE_FEED|g" \
  -e "s|__SETTLEMENT_WINDOW_SECONDS__|$SETTLEMENT_WINDOW_SECONDS|g" \
  "$ROOT/deploy/local/lunar.base.json" > "$DEPLOY/lunar.base.rendered.json"
if grep -q '__[A-Z_]*__' "$DEPLOY/lunar.base.rendered.json"; then
  die "unrendered placeholder in $DEPLOY/lunar.base.rendered.json"
fi
# Direct keys never call a verifier. The manifest still requires an HTTPS URL.
profile_args=(
  --finalized "$DEPLOY/deployment.json" --deployment-id "$DEPLOYMENT_ID"
  --rpc-url "https://127.0.0.1:$RPC_TLS_PORT"
  --protocol-server-url "https://127.0.0.1:$SERVERD_TLS_PORT"
  --indexer-url "https://127.0.0.1:$INDEXER_TLS_PORT"
  --verifier-url "https://127.0.0.1:$SERVERD_TLS_PORT"
  --inference-base "https://127.0.0.1:$KEYD_TLS_PORT/v1"
  --price-feed "$PRICE_FEED" --settlement-window-seconds "$SETTLEMENT_WINDOW_SECONDS"
)
node "$Z/scripts/deployment-profile.mjs" "${profile_args[@]}" --format trusted --out "$DEPLOY/trusted.json"
node "$Z/scripts/deployment-profile.mjs" "${profile_args[@]}" --format clientd \
  --base "$DEPLOY/lunar.base.rendered.json" --out "$DEPLOY/lunar.json.tmp"

# The vault has code where the manifest says.
addr=$(json "$DEPLOY/lunar.json.tmp" 'j.contract_address')
code=$(cast code "$addr" --rpc-url "$RPC")
[ -n "$code" ] && [ "$code" != 0x ] || die "no code at the vault address $addr"
for role in owner treasury; do
  [ "$(cast call "$addr" "$role()(address)" --rpc-url "$RPC")" = "$(cast to-check-sum-address "$OPERATOR")" ] \
    || die "the vault's $role is not the operator address"
done

# clientd accepts the manifest, and refuses a copy with a corrupted chain ID.
# zkapi-clientd has no offline validating command (config --status needs a
# saved profile and never reads the manifest; list-models needs keyd), so
# deploy/local/manifest-check runs clientd's own loader (the checks every
# clientd command makes before touching a wallet) inside the fork's module
# through a go build overlay, with a throwaway work dir under run/tmp.
clientd_check() {
  local virtual=$Z/zkapi-clientd/cmd/lunar-manifest-check/main.go
  local overlay=$RUN/tmp/manifest-check-overlay.json rc=0
  printf '{"Replace":{"%s":"%s"}}\n' "$virtual" "$ROOT/deploy/local/manifest-check/main.go" > "$overlay"
  (cd "$Z/zkapi-clientd" && go run -overlay "$overlay" "$virtual" "$1" "$CHAIN_ID") \
    >"$RUN/logs/clientd-validate.log" 2>&1 || rc=$?
  rm -f "$overlay"
  return "$rc"
}
clientd_check "$DEPLOY/lunar.json.tmp" || { cat "$RUN/logs/clientd-validate.log" >&2; die "zkapi-clientd refuses $DEPLOY/lunar.json"; }
cp "$RUN/logs/clientd-validate.log" "$DEPLOY/clientd-validate.json"
for corrupt in 'm.chain_id = 0' 'm.chain_id = 1' 'delete m.chain_id'; do
  node -e 'const fs = require("fs"); const m = JSON.parse(fs.readFileSync(process.argv[1], "utf8")); eval(process.argv[3]); fs.writeFileSync(process.argv[2], JSON.stringify(m));' \
    "$DEPLOY/lunar.json.tmp" "$RUN/tmp/lunar.corrupt.json" "$corrupt"
  if clientd_check "$RUN/tmp/lunar.corrupt.json"; then
    rm -f "$RUN/tmp/lunar.corrupt.json"
    die "the clientd check accepted a manifest with $corrupt; it validates nothing"
  fi
done
rm -f "$RUN/tmp/lunar.corrupt.json"
mv "$DEPLOY/lunar.json.tmp" "$DEPLOY/lunar.json"
chmod 644 "$DEPLOY/lunar.json" "$DEPLOY/trusted.json" "$DEPLOY/deployment.json"

log "deployed"
summary
