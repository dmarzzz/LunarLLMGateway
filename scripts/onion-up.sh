#!/usr/bin/env bash
# onion-up.sh: start the local test chain and serve it over three Tor onions.
# The manifest is run/deploy/lunar-onion.json. Keep run/onion/hs-* on restart.
# serverd always manages keys over loopback. Leases advertise one inference
# URL at a time, so use onion-down.sh before accepting loopback clients.
# When sourced, only define the helpers below.
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=../deploy/local/stack.lib.sh
source "$ROOT/deploy/local/stack.lib.sh"

# Fixed layout, all on 127.0.0.1.
ONION_RPC_EDGE_PORT=18750
ONION_SERVER_EDGE_PORT=18751
ONION_INDEXER_EDGE_PORT=18752
ONION_KEYD_EDGE_PORT=18753
ONION_ATTEST_PORT=18755
ONION_SOCKS_PORT=18756
SYSTEM_TOR_SOCKS=127.0.0.1:9050

ONION=$RUN/onion
ONION_MANIFEST=$RUN/deploy/lunar-onion.json
# shellcheck disable=SC2034 # for e2e-tor.sh
ONION_COMPONENTS=(onion-tor onion-attest onion-edge)

# Extend stack.lib.sh's component table, so stop_component and is_ours (the
# only code that signals anything) cover our processes with the same rules.
eval "stack_$(declare -f comm_of)"
eval "stack_$(declare -f marker_of)"
eval "stack_$(declare -f ports_of)"
comm_of() {
  case "$1" in
    onion-tor) echo tor ;;
    onion-edge) echo edge ;;
    onion-attest) echo attest ;;
    *) stack_comm_of "$1" ;;
  esac
}
marker_of() {
  case "$1" in
    onion-tor) echo "-f $ONION/torrc" ;;
    onion-edge) echo "--server-listen 127.0.0.1:$ONION_SERVER_EDGE_PORT" ;;
    onion-attest) echo "--listen 127.0.0.1:$ONION_ATTEST_PORT" ;;
    *) stack_marker_of "$1" ;;
  esac
}
ports_of() {
  case "$1" in
    onion-tor) echo "$ONION_SOCKS_PORT" ;;
    onion-edge) echo "$ONION_RPC_EDGE_PORT $ONION_SERVER_EDGE_PORT $ONION_INDEXER_EDGE_PORT $ONION_KEYD_EDGE_PORT" ;;
    onion-attest) echo "$ONION_ATTEST_PORT" ;;
    *) stack_ports_of "$1" ;;
  esac
}

# onion_host rpc|server|keyd: the service's v3 onion name.
onion_host() {
  local h
  h=$(tr -d '[:space:]' < "$ONION/hs-$1/hostname" 2>/dev/null) || return 1
  [[ "$h" =~ ^[a-z2-7]{56}\.onion$ ]] || return 1
  echo "$h"
}

# serverd_base: the --openrouter-inference-base of our running serverd.
serverd_base() {
  local pid
  pid=$(our_pid serverd) || return 1
  tr '\0' '\n' < "/proc/$pid/cmdline" | sed -n '/^--openrouter-inference-base$/{n;p;}'
}

# onion_curl SOCKS ARGS...: curl over Tor, trusting only the local CA. The
# name is resolved by Tor (--socks5-hostname).
onion_curl() {
  local socks=$1
  shift
  curl -fsS -m 60 --noproxy '' --socks5-hostname "$socks" --cacert "$RUN/ca/ca.crt" "$@"
}

# onions_reachable SOCKS: all three onions answer through SOCKS: the server
# serves exactly lunar-onion.json, the RPC is our chain, keyd is healthy.
onions_reachable() {
  local tmp=$ONION/.reach.$$ rc=0
  onion_curl "$1" -o "$tmp" "https://$(onion_host server)/config.json" 2>"$tmp.err" \
    && cmp -s "$tmp" "$ONION_MANIFEST" \
    && [ "$(onion_curl "$1" -H 'content-type: application/json' \
      --data '{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}' \
      "https://$(onion_host rpc)/" 2>"$tmp.err" | jq -r .result)" = "$(printf '0x%x' "$CHAIN_ID")" ] \
    && onion_curl "$1" -o /dev/null "https://$(onion_host keyd)/healthz" 2>"$tmp.err" || rc=1
  ONION_REACH_ERR=$(tr '\n' ' ' < "$tmp.err" 2>/dev/null || true)
  rm -f "$tmp" "$tmp.err"
  return "$rc"
}

# wait_onions TIMEOUT PREFERRED [FALLBACK]: poll until every onion answers;
# sets ONION_SOCKS to the SOCKS address that worked. FALLBACK is tried when
# PREFERRED accepts no connection, or still fails after a third of TIMEOUT.
wait_onions() {
  local t0=$SECONDS timeout=$1 preferred=$2 fallback=${3:-}
  while :; do
    ONION_REACH_ERR="nothing listens on $preferred"
    if port_listening "${preferred##*:}"; then
      if onions_reachable "$preferred"; then ONION_SOCKS=$preferred; return 0; fi
    elif [ -n "$fallback" ] && onions_reachable "$fallback"; then
      ONION_SOCKS=$fallback
      return 0
    fi
    if [ -n "$fallback" ] && [ $((SECONDS - t0)) -ge $((timeout / 3)) ] && onions_reachable "$fallback"; then
      ONION_SOCKS=$fallback
      return 0
    fi
    [ $((SECONDS - t0)) -lt "$timeout" ] || return 1
    sleep 2
  done
}

[ "${BASH_SOURCE[0]}" = "$0" ] || return 0

# ---- main ----
umask 077

BIN=$RUN/bin
DEPLOY=$RUN/deploy
CA=$RUN/ca
T0=$SECONDS

log() { echo "[onion-up] $*"; }
die() { echo "[onion-up] error: $*" >&2; exit 1; }

case "${1:-}" in
  '') ;;
  -h|--help) sed -n '2,6p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
  *) echo "usage: onion-up.sh" >&2; exit 2 ;;
esac
[ "$(uname -s)" = Linux ] || die "requires Linux"
TOR=$(command -v tor || echo /usr/sbin/tor)
[ -x "$TOR" ] || die "install Tor"
for t in python3 curl jq openssl go ss setsid sha256sum; do
  command -v "$t" >/dev/null 2>&1 || die "missing on PATH: $t"
done
mkdir -p "$ONION" "$ONION/tor-data" "$ONION"/hs-{rpc,server,keyd} "$PIDS" "$LOGS" "$RUN/tmp"
chmod 700 "$ONION" "$ONION/tor-data" "$ONION"/hs-*

# (1) Build the binaries and start the test chain.
log "build-zkapi (log: run/logs/onion-build.log)"
bash "$ROOT/scripts/build-zkapi.sh" > "$LOGS/onion-build.log" 2>&1 \
  || { tail -n 30 "$LOGS/onion-build.log" >&2; die "build-zkapi.sh failed"; }
bash "$ROOT/scripts/chain-up.sh"
(cd "$ROOT" && go build -o "$BIN/.lunar-verify.new" ./cmd/lunar-verify) || die "go build ./cmd/lunar-verify failed"
if cmp -s "$BIN/.lunar-verify.new" "$BIN/lunar-verify"; then
  rm -f "$BIN/.lunar-verify.new"
else
  mv -f "$BIN/.lunar-verify.new" "$BIN/lunar-verify"
fi
# shellcheck source=/dev/null
source "$RUN/zkapi.env" # ZKAPI_PROOF_SETUP_DIR (not exported)

# show_log NAME: the end of a component's log, on stderr.
show_log() {
  echo "[onion-up] last lines of run/logs/$1.log:" >&2
  tail -n 20 "$LOGS/$1.log" >&2 || true
}

# wait_up NAME HEALTH TIMEOUT PID
wait_up() {
  local name=$1 health=$2 pid=$4 deadline=$((SECONDS + $3))
  until "$health"; do
    kill -0 "$pid" 2>/dev/null || { show_log "$name"; die "$name exited"; }
    [ "$SECONDS" -lt "$deadline" ] || { show_log "$name"; die "$name not ready within $3s"; }
    sleep 1
  done
  is_ours "$name" "$pid" || die "$name answered, but pid $pid is not our $name"
  log "$name ready (pid $pid)"
}

# start NAME HEALTH TIMEOUT FILES CMD...: reuse our healthy instance when its
# argv, its binary and every file argument (plus the colon-separated FILES, or
# -) are unchanged, else restart it.
start() {
  local name=$1 health=$2 timeout=$3 files=$4 fp pid port a
  shift 4
  fp=$({
    printf '%s\n' "$@"
    for a in "$@" ${files//:/ }; do
      if [ -f "$a" ]; then sha256sum < "$a"; fi
    done
  } | sha256sum | cut -d' ' -f1)
  if pid=$(our_pid "$name") && [ "$(cat "$PIDS/$name.fp" 2>/dev/null || true)" = "$fp" ] && "$health"; then
    log "$name: reusing pid $pid"
    return 0
  fi
  stop_component "$name"
  for port in $(ports_of "$name"); do
    port_listening "$port" && die "$name: 127.0.0.1:$port is held by a process that is not ours; not touching it"
  done
  log "starting $name"
  # A log holds one run of Tor, so the bootstrap line below is this start's.
  [ "$name" != onion-tor ] || [ ! -f "$LOGS/$name.log" ] || mv -f "$LOGS/$name.log" "$LOGS/$name.log.1"
  printf '\n[onion-up] start %s\n' "$(date -u +%FT%TZ)" >> "$LOGS/$name.log"
  setsid nohup "$@" >> "$LOGS/$name.log" 2>&1 < /dev/null &
  pid=$!
  echo "$pid" > "$PIDS/$name.pid"
  echo "$fp" > "$PIDS/$name.fp"
  wait_up "$name" "$health" "$timeout" "$pid"
}

# (2) Our Tor.
sed -e "s|__ONION_DIR__|$ONION|g" -e "s|__LOG_DIR__|$LOGS|g" \
  -e "s|__SOCKS_PORT__|$ONION_SOCKS_PORT|g" -e "s|__RPC_EDGE_PORT__|$ONION_RPC_EDGE_PORT|g" \
  -e "s|__SERVER_EDGE_PORT__|$ONION_SERVER_EDGE_PORT|g" -e "s|__KEYD_EDGE_PORT__|$ONION_KEYD_EDGE_PORT|g" \
  "$ROOT/deploy/local/torrc.tmpl" > "$ONION/torrc.new"
! grep -v '^#' "$ONION/torrc.new" | grep -q '__[A-Z_]*__' || die "unrendered placeholder in $ONION/torrc.new"
"$TOR" --defaults-torrc /dev/null -f "$ONION/torrc.new" --verify-config > "$LOGS/onion-torrc-check.log" 2>&1 \
  || { cat "$LOGS/onion-torrc-check.log" >&2; die "tor refuses the rendered torrc"; }
mv -f "$ONION/torrc.new" "$ONION/torrc"
h_tor() {
  grep -q 'Bootstrapped 100%' "$LOGS/onion-tor.log" 2>/dev/null && port_listening "$ONION_SOCKS_PORT" \
    && onion_host rpc >/dev/null && onion_host server >/dev/null && onion_host keyd >/dev/null
}
tor_before=$(our_pid onion-tor || true)
start onion-tor h_tor 180 - "$TOR" --defaults-torrc /dev/null -f "$ONION/torrc"
H_RPC=$(onion_host rpc)
H_SERVER=$(onion_host server)
H_KEYD=$(onion_host keyd)
ONION_KEYD_BASE=https://$H_KEYD
LUNAR_INFERENCE_BASE="$ONION_KEYD_BASE/v1" bash "$ROOT/scripts/stack-up.sh"
[ "$(serverd_base)" = "$ONION_KEYD_BASE/v1" ] || die "serverd advertises the wrong inference URL"

# (3) The onion edge's own TLS leaf. local-ca.sh HOSTNAME would replace the
# main edge's key and certificate, so this one is issued here.
san=DNS:$H_RPC,DNS:$H_SERVER,DNS:$H_KEYD
if [ ! -s "$ONION/leaf.key" ] || [ "$(cat "$ONION/leaf.san" 2>/dev/null || true)" != "$san" ] \
  || ! openssl verify -CAfile "$CA/ca.crt" "$ONION/leaf.crt" >/dev/null 2>&1; then
  log "issuing the onion leaf"
  sed "s|__SAN__|$san|" "$ROOT/deploy/local/leaf.cnf" > "$ONION/leaf.cnf"
  openssl ecparam -name prime256v1 -genkey -noout -out "$ONION/leaf.key"
  openssl req -new -key "$ONION/leaf.key" -config "$ONION/leaf.cnf" -out "$ONION/leaf.csr"
  openssl x509 -req -in "$ONION/leaf.csr" -CA "$CA/ca.crt" -CAkey "$CA/ca.key" \
    -set_serial "0x$(openssl rand -hex 16)" -days 825 -sha256 \
    -extfile "$ONION/leaf.cnf" -extensions leaf_ext -out "$ONION/leaf.crt" 2>/dev/null
  openssl verify -CAfile "$CA/ca.crt" "$ONION/leaf.crt" >/dev/null || die "the new onion leaf does not verify"
  printf '%s\n' "$san" > "$ONION/leaf.san"
  rm -f "$ONION/leaf.csr" "$ONION/leaf.cnf"
fi

# (4) lunar-onion.json: the same deployment behind onion endpoints. Direct key
# mode never calls the verifier; the manifest still needs an https URL for it.
tmp=$ONION/lunar-onion.json.new
jq --arg rpc "https://$H_RPC" --arg server "https://$H_SERVER" --arg keyd "$ONION_KEYD_BASE" '
  .rpc_url = $rpc | .protocol_server_url = $server | .indexer_url = $server
  | .privacy_mode.verifier_url = $server | .privacy_mode.issuer_url = $keyd
  | .privacy_mode.openrouter_inference_base = $keyd + "/v1"
  | .limitations |= map(sub("operator.s local endpoints"; "operator'\''s Tor onion services"))' "$DEPLOY/lunar.json" > "$tmp"
jq -e '[.rpc_url, .protocol_server_url, .indexer_url, .privacy_mode.issuer_url, .privacy_mode.verifier_url,
  .privacy_mode.openrouter_inference_base] | all(test("^https://[a-z2-7]{56}[.]onion(/v1)?$"))' "$tmp" >/dev/null \
  || die "a service URL in $tmp is not an onion"
! grep -qF -e 127.0.0.1 -e 'local endpoints' "$tmp" || die "$tmp still names a local endpoint"
jq -e --slurpfile l "$DEPLOY/lunar.json" 'def rest: del(.rpc_url, .protocol_server_url, .indexer_url, .limitations,
  .privacy_mode.issuer_url, .privacy_mode.verifier_url, .privacy_mode.openrouter_inference_base);
  rest == ($l[0] | rest)' "$tmp" >/dev/null || die "$tmp differs from lunar.json in more than its endpoints"
# clientd's own loader accepts it (as chain-up.sh clientd_check).
Z=$ROOT/third_party/zkapi
virtual=$Z/zkapi-clientd/cmd/lunar-manifest-check/main.go
overlay=$RUN/tmp/onion-manifest-check-overlay.json
printf '{"Replace":{"%s":"%s"}}\n' "$virtual" "$ROOT/deploy/local/manifest-check/main.go" > "$overlay"
(cd "$Z/zkapi-clientd" && go run -overlay "$overlay" "$virtual" "$tmp" "$CHAIN_ID") > "$LOGS/onion-manifest-check.log" 2>&1 \
  || { cat "$LOGS/onion-manifest-check.log" >&2; die "zkapi-clientd refuses lunar-onion.json"; }
rm -f "$overlay"
# Wallets pin the manifest's bytes: replace it only when they changed.
if cmp -s "$tmp" "$ONION_MANIFEST"; then
  rm -f "$tmp"
else
  chmod 644 "$tmp"
  mv -f "$tmp" "$ONION_MANIFEST"
  log "wrote run/deploy/lunar-onion.json"
fi

# (5) attest for the onion endpoint, bound to keyd's onion key.
h_attest() { curl -fsS -m 5 -o /dev/null "http://127.0.0.1:$ONION_ATTEST_PORT/attestation?nonce=$(openssl rand -hex 32)" 2>/dev/null; }
start onion-attest h_attest 30 - \
  "$BIN/attest" --listen "127.0.0.1:$ONION_ATTEST_PORT" --backend mock --manifest "$ONION_MANIFEST" \
  --onion-pubkey "$ONION/hs-keyd/hs_ed25519_public_key" --mock-key "$RUN/attest/mock_ed25519.key"
# The key it printed at its (latest) start.
mock=$(sed -n 's/^mock pubkey .*: \([0-9a-f]\{64\}\)$/\1/p' "$LOGS/onion-attest.log" | tail -n 1)
[ -n "$mock" ] || die "onion-attest printed no mock public key"
printf '%s\n' "$mock" > "$ONION/mock-pubkey"

# (6) The onion edge. curl refuses to resolve .onion names, so the probe
# redirects the connection instead (--connect-to) and keeps name and SNI.
h_edge() {
  curl -fsS -m 5 --cacert "$CA/ca.crt" --connect-to "$H_SERVER:443:127.0.0.1:$ONION_SERVER_EDGE_PORT" \
    "https://$H_SERVER/config.json" 2>/dev/null | cmp -s - "$ONION_MANIFEST"
}
start onion-edge h_edge 30 - \
  "$BIN/edge" --cert "$ONION/leaf.crt" --key "$ONION/leaf.key" --static-config "$ONION_MANIFEST" \
  --proofs-dir "$ZKAPI_PROOF_SETUP_DIR" \
  --anvil "127.0.0.1:$ANVIL_PORT" --serverd "127.0.0.1:$SERVERD_PORT" \
  --indexer "127.0.0.1:$INDEXER_PORT" --keyd "127.0.0.1:$KEYD_PORT" --attest "127.0.0.1:$ONION_ATTEST_PORT" \
  --rpc-listen "127.0.0.1:$ONION_RPC_EDGE_PORT" --server-listen "127.0.0.1:$ONION_SERVER_EDGE_PORT" \
  --indexer-listen "127.0.0.1:$ONION_INDEXER_EDGE_PORT" --keyd-listen "127.0.0.1:$ONION_KEYD_EDGE_PORT"

# (7) Reachable over Tor, as a client sees it.
log "waiting for the onions to answer over Tor (up to 300s)"
t=$SECONDS
wait_onions 300 "$SYSTEM_TOR_SOCKS" "127.0.0.1:$ONION_SOCKS_PORT" \
  || die "the onions are not reachable over Tor: $ONION_REACH_ERR"
published="reachable $((SECONDS - t))s after the stack was ready"
[ "$tor_before" = "$(our_pid onion-tor)" ] && published="$published (Tor was already running)"
{
  printf 'ONION_RPC=%s\nONION_SERVER=%s\nONION_KEYD=%s\n' "$H_RPC" "$H_SERVER" "$H_KEYD"
  printf 'ONION_SOCKS=%s\nONION_MANIFEST=%s\n' "$ONION_SOCKS" "$ONION_MANIFEST"
} > "$ONION/onion.env"

log "up in $((SECONDS - T0))s; $published, through SOCKS $ONION_SOCKS"
log "  rpc     https://$H_RPC"
log "  server  https://$H_SERVER"
log "  keyd    https://$H_KEYD"
log "  try: curl --socks5-hostname $ONION_SOCKS --cacert run/ca/ca.crt https://$H_SERVER/config.json"
log "clients use run/deploy/lunar-onion.json; run/deploy/lunar.json (loopback) does not work for"
log "paid requests until scripts/onion-down.sh puts serverd's base back; if serverd stops, run onion-up.sh again"
