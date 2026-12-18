#!/usr/bin/env bash
# stack-up.sh: the operator stack on orbital-one, as user processes behind the
# TLS edge, on the chain scripts/chain-up.sh deployed. In the upstream order
# (third_party/zkapi/docs/deployment.md "Runtime", docker/aws/compose.yml),
# each waiting for the previous one's readiness:
#   indexer -> zkapi db init -> signer -> challenger (healthy before any
#   deposit) -> keyd -> serverd (direct key mode against keyd) -> attest -> edge
# Pidfiles in run/pids/, logs in run/logs/, state in run/{zkapi,keyd,signer,
# attest}/, secrets in run/secrets/ (0600, passed through the environment
# only). Ports: deploy/local/chain.env (public TLS) and stack.env (loopback).
# Idempotent: a running component of ours with the same command, binary and
# inputs that is healthy is reused; anything else of ours is restarted. A port
# held by a process that is not ours is an error, never a kill.
# Runs on orbital-one only: scripts/ob 'bash scripts/stack-up.sh'.
set -euo pipefail
umask 077

ROOT=$(cd "$(dirname "$0")/.." && pwd)
# shellcheck source=../deploy/local/stack.lib.sh
source "$ROOT/deploy/local/stack.lib.sh"
Z=$ROOT/third_party/zkapi
BIN=$RUN/bin
SECRETS=$RUN/secrets
DEPLOY=$RUN/deploy
ZK=$RUN/zkapi
CA=$RUN/ca
RPC=http://127.0.0.1:$ANVIL_PORT

log() { echo "[stack-up] $*"; }
die() { echo "[stack-up] error: $*" >&2; exit 1; }

case "${1:-}" in
  '') ;;
  -h|--help) sed -n '2,15p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
  *) echo "usage: stack-up.sh" >&2; exit 2 ;;
esac
[ "$(uname -s)" = Linux ] || die "runs on orbital-one only (scripts/ob 'bash scripts/stack-up.sh')"

# Preflight.
for t in go node npm curl jq cast ss openssl sha256sum setsid; do
  command -v "$t" >/dev/null 2>&1 || die "missing on PATH: $t"
done
for b in zkapi zkapi-indexerd zkapi-challenged; do
  [ -x "$BIN/$b" ] || die "missing $BIN/$b (run scripts/ob 'bash scripts/build-zkapi.sh')"
done
for f in "$DEPLOY/lunar.json" "$DEPLOY/trusted.json" "$DEPLOY/price-feed.addr" \
  "$RUN/zkapi.env" "$SECRETS/zkapi.env" "$CA/ca.crt" "$CA/leaf.crt" "$CA/leaf.key"; do
  [ -s "$f" ] || die "missing $f (run scripts/ob 'bash scripts/chain-up.sh')"
done
# shellcheck source=/dev/null
source "$RUN/zkapi.env" # ZKAPI_PROOF_SETUP_DIR (not exported)
[ -d "${ZKAPI_PROOF_SETUP_DIR:-}" ] || die "ZKAPI_PROOF_SETUP_DIR from run/zkapi.env is not a directory"

chain_hex=$(curl -fsS -m 5 -H 'content-type: application/json' \
  --data '{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}' "$RPC" 2>/dev/null | jq -r '.result // empty') \
  || die "anvil does not answer on $RPC (run scripts/ob 'bash scripts/chain-up.sh')"
[ -n "$chain_hex" ] && [ "$((chain_hex))" = "$CHAIN_ID" ] || die "the RPC on $RPC is not chain $CHAIN_ID"

VAULT=$(jq -r '.contract_address // empty' "$DEPLOY/lunar.json")
DEPLOY_BLOCK=$(jq -r '.deploy_block // empty' "$DEPLOY/lunar.json")
PRICE_FEED=$(tr -d '[:space:]' < "$DEPLOY/price-feed.addr")
[[ "$VAULT" =~ ^0x[0-9a-fA-F]{40}$ ]] || die "no vault address in $DEPLOY/lunar.json"
[[ "$DEPLOY_BLOCK" =~ ^[0-9]+$ ]] || die "no deploy_block in $DEPLOY/lunar.json"
[[ "$PRICE_FEED" =~ ^0x[0-9a-fA-F]{40}$ ]] || die "bad price feed address in $DEPLOY/price-feed.addr"
[ "$(jq -r '.chain_id' "$DEPLOY/lunar.json")" = "$CHAIN_ID" ] || die "run/deploy/lunar.json is for another chain"

mkdir -p "$PIDS" "$LOGS" "$ZK" "$RUN/keyd" "$RUN/signer" "$RUN/attest" "$BIN" "$SECRETS"
chmod 700 "$SECRETS"

# Go binaries: built aside and moved in only when they changed, so a running
# binary is never overwritten in place.
for b in edge keyd attest; do
  (cd "$ROOT" && go build -o "$BIN/.$b.new" "./cmd/$b") || die "go build ./cmd/$b failed"
  if [ -x "$BIN/$b" ] && cmp -s "$BIN/.$b.new" "$BIN/$b"; then
    rm -f "$BIN/.$b.new"
  else
    mv -f "$BIN/.$b.new" "$BIN/$b"
  fi
done

# Secrets, made once. The management key is shared by keyd (KEYD_MANAGEMENT_KEY)
# and serverd (ZKAPI_OPENROUTER_MANAGEMENT_KEY); neither takes it on argv.
if [ ! -s "$SECRETS/keyd.env" ]; then
  printf 'KEYD_MANAGEMENT_KEY=%s\n' "$(openssl rand -hex 32)" > "$SECRETS/keyd.env.tmp"
  mv "$SECRETS/keyd.env.tmp" "$SECRETS/keyd.env"
fi
mgmt=$(sed -n 's/^KEYD_MANAGEMENT_KEY=\([0-9a-f]\{64\}\)$/\1/p' "$SECRETS/keyd.env")
[ -n "$mgmt" ] || die "run/secrets/keyd.env has no valid KEYD_MANAGEMENT_KEY"
printf 'ZKAPI_OPENROUTER_MANAGEMENT_KEY=%s\n' "$mgmt" > "$SECRETS/serverd.env.tmp"
mv "$SECRETS/serverd.env.tmp" "$SECRETS/serverd.env"
unset mgmt
# The challenge signer's key: a fresh dedicated key, made once and funded below
# (not an account of the public anvil mnemonic, whose keys anvil prints to its
# log). An older signer.env without the marker line is replaced.
if ! grep -qx 'SIGNER_KEY_SOURCE=random' "$SECRETS/signer.env" 2>/dev/null; then
  cast wallet new --json > "$SECRETS/signer.json"
  {
    printf 'ZKAPI_CHALLENGE_PRIVATE_KEY=%s\n' "$(jq -r '.[0].private_key' "$SECRETS/signer.json")"
    printf 'SIGNER_ADDRESS=%s\n' "$(jq -r '.[0].address' "$SECRETS/signer.json")"
    printf 'SIGNER_KEY_SOURCE=random\n'
  } > "$SECRETS/signer.env.tmp"
  rm -f "$SECRETS/signer.json"
  mv "$SECRETS/signer.env.tmp" "$SECRETS/signer.env"
fi
chmod 600 "$SECRETS"/*
SIGNER_ADDRESS=$(sed -n 's/^SIGNER_ADDRESS=\(0x[0-9a-fA-F]\{40\}\)$/\1/p' "$SECRETS/signer.env")
[ -n "$SIGNER_ADDRESS" ] || die "run/secrets/signer.env has no SIGNER_ADDRESS"
SIGNER_ADDRESS=${SIGNER_ADDRESS,,}
cast rpc anvil_setBalance "$SIGNER_ADDRESS" 0x56bc75e2d63100000 --rpc-url "$RPC" >/dev/null # 100 ETH

# Deployment binding: server.db, the indexer cursor and the challenger
# checkpoint belong to one deployment. After a fresh chain-up they are wiped
# (and our components stopped) before anything starts.
dep_sha=$(sha256sum "$DEPLOY/trusted.json" | cut -d' ' -f1)
if [ "$(cat "$ZK/deployment.sha" 2>/dev/null || true)" != "$dep_sha" ]; then
  log "new deployment $(jq -r '.trusted_deployment.deployment_id // "?"' "$DEPLOY/trusted.json"); resetting run/zkapi"
  bash "$ROOT/scripts/stack-down.sh" >/dev/null
  rm -f "$ZK"/server.db "$ZK"/server.db-* "$ZK"/indexer.cursor* "$ZK"/challenges.json*
  printf '%s\n' "$dep_sha" > "$ZK/deployment.sha"
fi
# The challenger's checkpoint is also bound to its sender: a new signer key
# (e.g. a replaced signer.env) restarts the challenger from a fresh checkpoint.
if [ "$(cat "$ZK/challenger.sender" 2>/dev/null || true)" != "$SIGNER_ADDRESS" ]; then
  bash "$ROOT/scripts/stack-down.sh" challenger signer >/dev/null
  rm -f "$ZK"/challenges.json*
  printf '%s\n' "$SIGNER_ADDRESS" > "$ZK/challenger.sender"
fi

# Signer sidecar, run from a copy under run/signer (ob syncs wipe node_modules
# in third_party).
#
# LOCAL-ONLY SHIM: upstream signer.mjs accepts only chains 1 and 11155111
# (parseChainId and createSigner). On the local chain 31337 the copy gets a
# narrow sed that adds 31337 to exactly those two allowlists, and the script
# refuses to continue unless both sites changed. Follow-up: land an opt-in
# local-chain patch (with a test) on the fork's lunar branch and drop this.
SIG_SRC=$Z/docker/aws/signer
for f in server.mjs signer.mjs package.json package-lock.json; do
  [ -s "$SIG_SRC/$f" ] || die "missing $SIG_SRC/$f"
  cp "$SIG_SRC/$f" "$RUN/signer/.$f.new"
done
if [ "$CHAIN_ID" = 31337 ]; then
  s=$RUN/signer/.signer.mjs.new
  [ "$(grep -cF "if (value !== '1' && value !== '11155111') throw" "$s")" = 1 ] \
    && [ "$(grep -cF "requireValid(chainId === 1n || chainId === 11155111n, " "$s")" = 1 ] \
    || die "signer.mjs chain allowlist moved upstream; the local 31337 shim no longer applies"
  sed -i \
    -e "s/if (value !== '1' && value !== '11155111') throw/if (value !== '1' \&\& value !== '11155111' \&\& value !== '31337') throw/" \
    -e "s/requireValid(chainId === 1n || chainId === 11155111n, /requireValid(chainId === 1n || chainId === 11155111n || chainId === 31337n, /" \
    "$s"
  [ "$(grep -cF "if (value !== '1' && value !== '11155111' && value !== '31337') throw" "$s")" = 1 ] \
    && [ "$(grep -cF "requireValid(chainId === 1n || chainId === 11155111n || chainId === 31337n, " "$s")" = 1 ] \
    && [ "$(grep -c '31337' "$s")" = 2 ] \
    || die "the local 31337 signer shim did not apply cleanly"
fi
for f in server.mjs signer.mjs package.json package-lock.json; do
  if cmp -s "$RUN/signer/.$f.new" "$RUN/signer/$f"; then
    rm -f "$RUN/signer/.$f.new"
  else
    mv -f "$RUN/signer/.$f.new" "$RUN/signer/$f"
  fi
done
lock_sha=$(sha256sum "$RUN/signer/package-lock.json" | cut -d' ' -f1)
if [ "$(cat "$RUN/signer/.lock.sha" 2>/dev/null || true)" != "$lock_sha" ] || [ ! -d "$RUN/signer/node_modules/ethers" ]; then
  log "installing the signer's dependencies (npm ci)"
  (cd "$RUN/signer" && npm ci --omit=dev --no-audit --no-fund) > "$LOGS/signer-npm.log" 2>&1 \
    || { tail -n 20 "$LOGS/signer-npm.log" >&2; die "npm ci in run/signer failed"; }
  printf '%s\n' "$lock_sha" > "$RUN/signer/.lock.sha"
fi

# fingerprint ENVFILES EXTRAFILES CMD...: identifies a component's launch: its
# argv, the content of every file argument (state under run/zkapi, run/keyd
# and run/attest excluded), its env files and extra input files. Only a hash
# is kept.
fingerprint() {
  local envfiles=$1 extra=$2 a f
  shift 2
  {
    printf '%s\n' "$@"
    for a in "$@"; do
      case "$a" in "$ZK"/* | "$RUN/keyd"/* | "$RUN/attest"/*) continue ;; esac
      if [ -f "$a" ]; then sha256sum < "$a"; fi
    done
    for f in ${envfiles//:/ } ${extra//:/ }; do
      [ "$f" = - ] || sha256sum < "$f"
    done
  } | sha256sum | cut -d' ' -f1
}

# wait_ready NAME HEALTH TIMEOUT PID
wait_ready() {
  local name=$1 health=$2 timeout=$3 pid=$4 deadline=$((SECONDS + $3))
  while :; do
    if "$health"; then
      is_ours "$name" "$pid" || die "$name answered, but pid $pid is not our $name"
      log "$name ready (pid $pid)"
      return 0
    fi
    if ! kill -0 "$pid" 2>/dev/null; then
      echo "[stack-up] $name exited; last lines of run/logs/$name.log:" >&2
      tail -n 20 "$LOGS/$name.log" >&2 || true
      exit 1
    fi
    if [ "$SECONDS" -ge "$deadline" ]; then
      echo "[stack-up] $name not ready within ${timeout}s; last lines of run/logs/$name.log:" >&2
      tail -n 20 "$LOGS/$name.log" >&2 || true
      exit 1
    fi
    sleep 1
  done
}

# start NAME HEALTH TIMEOUT ENVFILES EXTRAFILES CMD...: reuse our healthy
# instance with the same fingerprint, else stop ours and launch. ENVFILES
# (colon-separated, or -) are sourced into the child's environment only.
start() {
  local name=$1 health=$2 timeout=$3 envfiles=$4 extra=$5 fp pid port f
  shift 5
  fp=$(fingerprint "$envfiles" "$extra" "$@")
  if pid=$(our_pid "$name") && [ "$(cat "$PIDS/$name.fp" 2>/dev/null || true)" = "$fp" ]; then
    if "$health"; then
      log "$name: reusing pid $pid"
      return 0
    fi
    log "$name: pid $pid is running but not ready yet; waiting"
    wait_ready "$name" "$health" "$timeout" "$pid"
    return 0
  fi
  stop_component "$name"
  for port in $(ports_of "$name"); do
    port_listening "$port" && die "$name: 127.0.0.1:$port is held by a process that is not ours; not touching it"
  done
  log "starting $name"
  printf '\n[stack-up] start %s\n' "$(date -u +%FT%TZ)" >> "$LOGS/$name.log"
  (
    set -a
    for f in ${envfiles//:/ }; do
      # shellcheck source=/dev/null
      [ "$f" = - ] || . "$f"
    done
    set +a
    exec setsid nohup "$@" >> "$LOGS/$name.log" 2>&1 < /dev/null
  ) &
  pid=$!
  echo "$pid" > "$PIDS/$name.pid"
  echo "$fp" > "$PIDS/$name.fp"
  wait_ready "$name" "$health" "$timeout" "$pid"
}

probe() { curl -fsS -m 5 -o /dev/null "$@" 2>/dev/null; }
h_indexer() { probe "http://127.0.0.1:$INDEXER_PORT/health"; }
h_signer() {
  local body
  body=$(curl -fsS -m 5 "http://127.0.0.1:$SIGNER_PORT/health" 2>/dev/null) || return 1
  [ "$(jq -r '.sender // empty' <<<"$body" | tr 'A-F' 'a-f')" = "$SIGNER_ADDRESS" ]
}
h_challenger() { probe "http://127.0.0.1:$CHALLENGER_STATUS_PORT/livez"; }
h_keyd() { probe "http://127.0.0.1:$KEYD_PORT/healthz"; }
h_serverd() { probe "http://127.0.0.1:$SERVERD_PORT/health"; }
h_attest() { probe "http://127.0.0.1:$ATTEST_PORT/attestation?nonce=$(openssl rand -hex 32)"; }
h_edge() { probe --cacert "$CA/ca.crt" "https://127.0.0.1:$SERVERD_TLS_PORT/config.json"; }

# (1) Indexer.
start indexer h_indexer "$READY_TIMEOUT_INDEXER" - - \
  env RUST_LOG=info "$BIN/zkapi-indexerd" --listen "127.0.0.1:$INDEXER_PORT" --rpc-url "$RPC" \
  --contract-address "$VAULT" --from-block "$DEPLOY_BLOCK" --chain-id "$CHAIN_ID" \
  --confirmations "$INDEXER_CONFIRMATIONS" --max-head-age-secs "$INDEXER_MAX_HEAD_AGE" \
  --cursor-path "$ZK/indexer.cursor"

# (2) The server database, bound to this deployment (before the challenger
# and serverd).
if [ ! -s "$ZK/server.db" ]; then
  log "zkapi db init"
  "$BIN/zkapi" --proof-setup-dir "$ZKAPI_PROOF_SETUP_DIR" db init \
    --deployment "$DEPLOY/trusted.json" --db "$ZK/server.db" > "$LOGS/db-init.log" 2>&1 \
    || { tail -n 20 "$LOGS/db-init.log" >&2; die "zkapi db init failed"; }
fi

# (3) Challenge signer.
start signer h_signer "$READY_TIMEOUT" "$SECRETS/signer.env" "$RUN/signer/signer.mjs:$RUN/signer/package-lock.json" \
  env ZKAPI_CHALLENGE_CHAIN_ID="$CHAIN_ID" ZKAPI_CHALLENGE_VAULT="$VAULT" ZKAPI_CHALLENGE_RPC_URL="$RPC" \
  ZKAPI_CHALLENGE_LISTEN_HOST=127.0.0.1 ZKAPI_CHALLENGE_PORT="$SIGNER_PORT" \
  ZKAPI_CHALLENGE_MAX_FEE_PER_GAS_WEI="$ZKAPI_CHALLENGE_MAX_FEE_PER_GAS_WEI" \
  ZKAPI_CHALLENGE_PRIORITY_FEE_PER_GAS_WEI="$ZKAPI_CHALLENGE_PRIORITY_FEE_PER_GAS_WEI" \
  ZKAPI_CHALLENGE_MAX_PRIORITY_FEE_PER_GAS_WEI="$SIGNER_MAX_PRIORITY_FEE_PER_GAS_WEI" \
  node "$RUN/signer/server.mjs"

# (4) Challenger: healthy before the first deposit.
start challenger h_challenger "$READY_TIMEOUT" - - \
  env RUST_LOG=info "$BIN/zkapi-challenged" --rpc-url "http://127.0.0.1:$SIGNER_PORT" \
  --indexer-url "http://127.0.0.1:$INDEXER_PORT" --sender "$SIGNER_ADDRESS" \
  --deployment "$DEPLOY/trusted.json" \
  --settlement-window-seconds "$((LEASE_TTL + SETTLEMENT_GRACE + SETTLEMENT_DEADLINE))" \
  --chain-id "$CHAIN_ID" --contract-address "$VAULT" --from-block "$DEPLOY_BLOCK" \
  --confirmations "$CHALLENGER_CONFIRMATIONS" --db-path "$ZK/server.db" \
  --checkpoint "$ZK/challenges.json" --proof-setup-dir "$ZKAPI_PROOF_SETUP_DIR" \
  --max-fee-per-gas-wei "$ZKAPI_CHALLENGE_MAX_FEE_PER_GAS_WEI" \
  --max-priority-fee-per-gas-wei "$ZKAPI_CHALLENGE_MAX_PRIORITY_FEE_PER_GAS_WEI" \
  --priority-fee-per-gas-wei "$ZKAPI_CHALLENGE_PRIORITY_FEE_PER_GAS_WEI" \
  --status-listen "127.0.0.1:$CHALLENGER_STATUS_PORT"

# (5) keyd (the management key from its environment).
start keyd h_keyd "$READY_TIMEOUT" "$SECRETS/keyd.env" - \
  "$BIN/keyd" --config "$ROOT/deploy/local/keyd.json" --listen "127.0.0.1:$KEYD_PORT" \
  --state-dir "$RUN/keyd"

# (6) serverd in direct key mode against keyd. The API base has no /v1:
# serverd appends /v1/keys itself and hands out {base}/v1 as every lease's
# inference base, which the client checks against the manifest's
# openrouter_inference_base (https://127.0.0.1:$KEYD_TLS_PORT/v1). So the base
# is keyd's TLS origin on the edge (which routes /v1/keys* to keyd), and
# serverd trusts the local CA through SSL_CERT_FILE (reqwest's native-tls
# backend reads it through OpenSSL's default verify paths).
start serverd h_serverd "$READY_TIMEOUT" "$SECRETS/zkapi.env:$SECRETS/serverd.env" "$CA/ca.crt" \
  env RUST_LOG=info ZKAPI_REQUEST_LIMIT_MAX_USD_MICROS="$ZKAPI_REQUEST_LIMIT_MAX_USD_MICROS" \
  SSL_CERT_FILE="$CA/ca.crt" \
  "$BIN/zkapi" --protocol-version 2 --chain-id "$CHAIN_ID" --contract-address "$VAULT" \
  --request-charge-cap "$REQUEST_CHARGE_CAP" --proof-setup-dir "$ZKAPI_PROOF_SETUP_DIR" \
  serverd --listen "127.0.0.1:$SERVERD_PORT" --indexer-url "http://127.0.0.1:$INDEXER_PORT" \
  --native-billing-rpc-url "$RPC" --native-price-feed-address "$PRICE_FEED" \
  --native-price-feed-decimals 8 --native-price-max-age-seconds 4500 \
  --openrouter-lease-ttl-seconds "$LEASE_TTL" --openrouter-settlement-grace-seconds "$SETTLEMENT_GRACE" \
  --openrouter-settlement-deadline-seconds "$SETTLEMENT_DEADLINE" \
  --deployment "$DEPLOY/trusted.json" --db-path "$ZK/server.db" \
  --openrouter-api-base "https://127.0.0.1:$KEYD_TLS_PORT"

# (7) attest, mock backend, bound to the manifest and the edge's TLS key.
start attest h_attest "$READY_TIMEOUT" - - \
  "$BIN/attest" --listen "127.0.0.1:$ATTEST_PORT" --backend mock --manifest "$DEPLOY/lunar.json" \
  --tls-cert "$CA/leaf.crt" --mock-key "$RUN/attest/mock_ed25519.key"

# (8) The TLS edge on the manifest's public origins.
start edge h_edge "$READY_TIMEOUT" - "$CA/leaf.key" \
  "$BIN/edge" --cert "$CA/leaf.crt" --key "$CA/leaf.key" --static-config "$DEPLOY/lunar.json" \
  --proofs-dir "$ZKAPI_PROOF_SETUP_DIR" \
  --anvil "127.0.0.1:$ANVIL_PORT" --serverd "127.0.0.1:$SERVERD_PORT" \
  --indexer "127.0.0.1:$INDEXER_PORT" --keyd "127.0.0.1:$KEYD_PORT" --attest "127.0.0.1:$ATTEST_PORT" \
  --rpc-listen "127.0.0.1:$RPC_TLS_PORT" --server-listen "127.0.0.1:$SERVERD_TLS_PORT" \
  --indexer-listen "127.0.0.1:$INDEXER_TLS_PORT" --keyd-listen "127.0.0.1:$KEYD_TLS_PORT" \
  --verifier-listen "127.0.0.1:$VERIFIER_TLS_PORT"

log "operator stack is up: https://127.0.0.1:{$RPC_TLS_PORT..$VERIFIER_TLS_PORT} (CA run/ca/ca.crt)"
