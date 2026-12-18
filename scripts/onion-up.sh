#!/usr/bin/env bash
# onion-up.sh: publish the operator stack as Tor onion services, so a client
# reaches the box without any loopback or clearnet address. On top of
# build-zkapi.sh, chain-up.sh and stack-up.sh (all idempotent) it runs:
#   - our own Tor (/usr/sbin/tor, run/onion/torrc, SocksPort 18756) with three
#     onions, port 443 only: rpc, server (also the indexer) and keyd
#   - a second attest (18755), bound to lunar-onion.json and keyd's onion key
#   - a second edge (18750-18754) with a local-CA leaf for the onion names
#   - a loopback CONNECT shim (18757) and serverd restarted on the onion base
# and writes run/deploy/lunar-onion.json (lunar.json with onion endpoints).
# Onion keys, and so the addresses, are kept in run/onion/hs-*. Idempotent.
# While it is up, lunar.json does not work for paid requests; undo everything
# with scripts/onion-down.sh (not stack-up.sh, whose serverd refuses to start
# over unsettled onion leases). After a crash or a reboot run this again: it
# settles what was open. The system Tor is used as a client, never touched.
# Runs on orbital-one only: scripts/ob 'bash scripts/onion-up.sh'.
#
# Sourced (by onion-down.sh and e2e-tor.sh), it only defines the layout and
# the helpers down to the "main" line below.
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=../deploy/local/stack.lib.sh
source "$ROOT/deploy/local/stack.lib.sh"

# Fixed layout, all on 127.0.0.1.
ONION_RPC_EDGE_PORT=18750
ONION_SERVER_EDGE_PORT=18751
ONION_INDEXER_EDGE_PORT=18752
ONION_KEYD_EDGE_PORT=18753
ONION_VERIFIER_EDGE_PORT=18754
ONION_ATTEST_PORT=18755
ONION_SOCKS_PORT=18756
ONION_SHIM_PORT=18757
SYSTEM_TOR_SOCKS=127.0.0.1:9050

ONION=$RUN/onion
ONION_MANIFEST=$RUN/deploy/lunar-onion.json
ONION_SHIM=$ONION/connect-shim.py
LOOPBACK_KEYD_BASE=https://127.0.0.1:$KEYD_TLS_PORT
# shellcheck disable=SC2034 # for e2e-tor.sh
ONION_COMPONENTS=(onion-tor onion-attest onion-edge onion-shim)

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
    onion-shim) echo python3 ;;
    *) stack_comm_of "$1" ;;
  esac
}
marker_of() {
  case "$1" in
    onion-tor) echo "-f $ONION/torrc" ;;
    onion-edge) echo "--server-listen 127.0.0.1:$ONION_SERVER_EDGE_PORT" ;;
    onion-attest) echo "--listen 127.0.0.1:$ONION_ATTEST_PORT" ;;
    onion-shim) echo "$ONION_SHIM" ;;
    *) stack_marker_of "$1" ;;
  esac
}
ports_of() {
  case "$1" in
    onion-tor) echo "$ONION_SOCKS_PORT" ;;
    onion-edge) echo "$ONION_RPC_EDGE_PORT $ONION_SERVER_EDGE_PORT $ONION_INDEXER_EDGE_PORT $ONION_KEYD_EDGE_PORT $ONION_VERIFIER_EDGE_PORT" ;;
    onion-attest) echo "$ONION_ATTEST_PORT" ;;
    onion-shim) echo "$ONION_SHIM_PORT" ;;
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

# serverd_base: the --openrouter-api-base of our running serverd.
serverd_base() {
  local pid
  pid=$(our_pid serverd) || return 1
  tr '\0' '\n' < "/proc/$pid/cmdline" | sed -n '/^--openrouter-api-base$/{n;p;}'
}

# foreign_leases BASE: "N M": N leases and key deletions in serverd's database
# that a serverd on BASE counts as another API base's, M of them recorded under
# a base that is not our keyd (neither its loopback origin nor an onion). Same
# queries as nullifier_store.rs key_source_backlog. A database that does not
# exist, or of an earlier deployment (stack-up.sh wipes it), holds none.
foreign_leases() {
  if [ ! -s "$RUN/zkapi/server.db" ] \
    || [ "$(cat "$RUN/zkapi/deployment.sha" 2>/dev/null)" != "$(sha256sum "$RUN/deploy/trusted.json" 2>/dev/null | cut -d' ' -f1)" ]; then
    echo "0 0"
    return 0
  fi
  python3 - "$RUN/zkapi/server.db" "$1" "$LOOPBACK_KEYD_BASE" <<'PY'
import re, sqlite3, sys, time
path, base, loopback = sys.argv[1:]
db = sqlite3.connect(f"file:{path}?mode=ro", uri=True, timeout=10)
args = {"now": int(time.time()), "base": base}
total = unknown = 0
for sql in (
    "SELECT key_source_identity, COUNT(*) FROM openrouter_leases"
    " WHERE status IN ('active', 'retiring', 'disabled', 'revoking')"
    " AND COALESCE(delivered, 1) != 0 AND charge_basis IS NULL"
    " AND (settlement_deadline_at IS NULL OR settlement_deadline_at > :now)"
    " AND key_source_identity != :base GROUP BY 1",
    "SELECT l.key_source_identity, COUNT(*) FROM provider_key_cleanup AS c JOIN openrouter_leases AS l"
    " ON l.client_request_id = c.client_request_id"
    " WHERE l.expires_at > :now AND l.key_source_identity != :base GROUP BY 1",
):
    for identity, n in db.execute(sql, args):
        total += n
        if identity != loopback and not re.fullmatch(r"https://[a-z2-7]{56}\.onion", identity):
            unknown += n
print(total, unknown)
PY
}

# serverd refuses to start while its database holds unsettled leases issued
# under another API base (routes.rs ensure_key_sources_drained), because in
# general that base cannot measure their usage. Here the loopback base and the
# onion base are two addresses of one keyd (same keys, same management key),
# and serverd settles any lease by its key hash at the base it runs on
# (processor_v2.rs settle_openrouter_lease). So a serverd on either base
# measures and charges the leases of both, and the base switches below pass
# upstream's override for "a source that still serves those leases at a new
# URL". That needs no drain, and works with serverd crashed or stopped too.
# scripts/stack-up.sh does not pass it: run alone over unsettled onion leases,
# its serverd refuses to start, and either onion script recovers from that.

# can_switch BASE: no unsettled lease is of a base that is not our keyd.
can_switch() {
  local n unknown
  read -r n unknown < <(foreign_leases "$1") || { echo "[onion] cannot read serverd's leases" >&2; return 1; }
  if [ "$unknown" != 0 ]; then
    echo "[onion] $unknown unsettled lease(s) belong to an API base that is not our keyd; not switching serverd" >&2
    return 1
  fi
  [ "$n" = 0 ] || echo "[onion] serverd takes over $n unsettled lease(s) issued under keyd's other address"
}

# loopback_stack_up: scripts/stack-up.sh, its serverd on the loopback base
# even when the database holds unsettled onion leases.
loopback_stack_up() {
  can_switch "$LOOPBACK_KEYD_BASE" || return 1
  ZKAPI_ALLOW_KEY_SOURCE_SWITCH=true bash "$ROOT/scripts/stack-up.sh"
}

# wait_settled BASE: until every lease of another base is settled (at most the
# lease TTL plus settlement). From then on serverd starts on BASE without the
# override, so also through scripts/stack-up.sh alone.
wait_settled() {
  local deadline=$((SECONDS + LEASE_TTL + 120)) n told=
  while :; do
    read -r n _ < <(foreign_leases "$1") || return 1
    [ "$n" != 0 ] || return 0
    if [ "$SECONDS" -ge "$deadline" ]; then
      echo "[onion] $n lease(s) of serverd's other base are still unsettled" >&2
      return 1
    fi
    [ -n "$told" ] || echo "[onion] waiting for serverd to settle $n onion lease(s)"
    told=1
    sleep 3
  done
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
SECRETS=$RUN/secrets
DEPLOY=$RUN/deploy
CA=$RUN/ca
T0=$SECONDS

log() { echo "[onion-up] $*"; }
die() { echo "[onion-up] error: $*" >&2; exit 1; }

case "${1:-}" in
  '') ;;
  -h|--help) sed -n '2,17p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
  *) echo "usage: onion-up.sh" >&2; exit 2 ;;
esac
[ "$(uname -s)" = Linux ] || die "runs on orbital-one only (scripts/ob 'bash scripts/onion-up.sh')"
TOR=/usr/sbin/tor
[ -x "$TOR" ] || die "missing $TOR"
for t in python3 curl jq openssl go ss setsid sha256sum; do
  command -v "$t" >/dev/null 2>&1 || die "missing on PATH: $t"
done
mkdir -p "$ONION" "$ONION/tor-data" "$ONION"/hs-{rpc,server,keyd} "$PIDS" "$LOGS" "$RUN/tmp"
chmod 700 "$ONION" "$ONION/tor-data" "$ONION"/hs-*

# (1) The operator stack. stack-up.sh puts serverd (back) on its loopback
# base, which gives step (7) a known command line to start from.
log "build-zkapi (log: run/logs/onion-build.log)"
bash "$ROOT/scripts/build-zkapi.sh" > "$LOGS/onion-build.log" 2>&1 \
  || { tail -n 30 "$LOGS/onion-build.log" >&2; die "build-zkapi.sh failed"; }
bash "$ROOT/scripts/chain-up.sh"
loopback_stack_up || die "stack-up.sh failed"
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
  .chain_id as $chain | .rpc_url = $rpc | .protocol_server_url = $server | .indexer_url = $server
  | .privacy_mode.verifier_url = $server | .privacy_mode.issuer_url = $keyd
  | .privacy_mode.openrouter_inference_base = $keyd + "/v1"
  | .limitations |= map(if test("reachable only through the operator.s local endpoints") then
      "Local prototype network: anvil chain \($chain) on orbital-one, reachable only through the operator'\''s Tor onion services; test money only."
    else . end)' "$DEPLOY/lunar.json" > "$tmp"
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
  --indexer-listen "127.0.0.1:$ONION_INDEXER_EDGE_PORT" --keyd-listen "127.0.0.1:$ONION_KEYD_EDGE_PORT" \
  --verifier-listen "127.0.0.1:$ONION_VERIFIER_EDGE_PORT"

# (7) serverd on the onion base. serverd has one base for its key API calls
# and for the inference base it puts in every lease, and the client refuses a
# lease whose base is not the manifest's. So the base must be keyd's onion.
# serverd sits next to keyd, though, and its key API timeout is 30 s: the shim
# hands its connections to that name straight to the onion edge (same name,
# same certificate) instead of through Tor. This is operator side only; the
# client never uses the shim.
cat > "$ONION_SHIM.new" <<'PY'
"""connect-shim.py HOST LISTEN_PORT EDGE_PORT: a loopback HTTP CONNECT proxy
for serverd that accepts exactly HOST:443 and pipes it to 127.0.0.1:EDGE_PORT.
Anything else gets 403. Written by scripts/onion-up.sh; logs nothing."""
import asyncio
import sys

HOST, LISTEN, EDGE = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])


async def pipe(reader, writer):
    try:
        while data := await reader.read(65536):
            writer.write(data)
            await writer.drain()
        writer.write_eof()
    except (OSError, RuntimeError):
        writer.close()


async def handle(reader, writer):
    edge = None
    try:
        head = await asyncio.wait_for(reader.readuntil(b"\r\n\r\n"), 10)
        if head.split(b"\r\n", 1)[0].split(b" ")[:2] != [b"CONNECT", f"{HOST}:443".encode()]:
            writer.write(b"HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
            await writer.drain()
            return
        edge_reader, edge = await asyncio.open_connection("127.0.0.1", EDGE)
        writer.write(b"HTTP/1.1 200 Connection established\r\n\r\n")
        await asyncio.gather(pipe(reader, edge), pipe(edge_reader, writer))
    except (OSError, asyncio.TimeoutError, asyncio.IncompleteReadError, asyncio.LimitOverrunError):
        pass
    finally:
        for w in (edge, writer):
            if w is not None:
                w.close()


async def main():
    server = await asyncio.start_server(handle, "127.0.0.1", LISTEN, limit=8192)
    async with server:
        await server.serve_forever()


asyncio.run(main())
PY
mv -f "$ONION_SHIM.new" "$ONION_SHIM"
shim_curl() { curl -sS -m 5 -o /dev/null --cacert "$CA/ca.crt" --noproxy '' --proxy "http://127.0.0.1:$ONION_SHIM_PORT" "$@" 2>/dev/null; }
h_shim() { shim_curl -f "$ONION_KEYD_BASE/healthz"; }
start onion-shim h_shim 30 - python3 "$ONION_SHIM" "$H_KEYD" "$ONION_SHIM_PORT" "$ONION_KEYD_EDGE_PORT"
code=$(shim_curl -w '%{http_connect}' "https://$H_SERVER/health" || true)
[ "$code" = 403 ] || die "the CONNECT shim answered $code for another host, want 403"

can_switch "$ONION_KEYD_BASE" || die "serverd stays on its loopback base"
pid=$(our_pid serverd) || die "serverd is not running after stack-up.sh"
mapfile -d '' -t argv < "/proc/$pid/cmdline"
found=0
for i in "${!argv[@]}"; do
  if [ "${argv[$i]}" = --openrouter-api-base ]; then
    [ "${argv[$((i + 1))]:-}" = "$LOOPBACK_KEYD_BASE" ] || die "serverd's base is not $LOOPBACK_KEYD_BASE"
    argv[i + 1]=$ONION_KEYD_BASE
    found=$((found + 1))
  fi
done
[ "$found" = 1 ] || die "serverd's command line has --openrouter-api-base $found times, want once"
stop_component serverd
port_listening "$SERVERD_PORT" && die "127.0.0.1:$SERVERD_PORT is still held after serverd stopped"
log "starting serverd on the onion base"
printf '\n[onion-up] start %s (onion base)\n' "$(date -u +%FT%TZ)" >> "$LOGS/serverd.log"
(
  set -a
  # shellcheck source=/dev/null
  . "$SECRETS/zkapi.env"
  # shellcheck source=/dev/null
  . "$SECRETS/serverd.env"
  set +a
  exec setsid nohup env -u NO_PROXY -u no_proxy -u https_proxy RUST_LOG=info \
    ZKAPI_ALLOW_KEY_SOURCE_SWITCH=true ZKAPI_REQUEST_LIMIT_MAX_USD_MICROS="$ZKAPI_REQUEST_LIMIT_MAX_USD_MICROS" SSL_CERT_FILE="$CA/ca.crt" \
    HTTPS_PROXY="http://127.0.0.1:$ONION_SHIM_PORT" "${argv[@]}" >> "$LOGS/serverd.log" 2>&1 < /dev/null
) &
pid=$!
echo "$pid" > "$PIDS/serverd.pid"
# Never stack-up.sh's fingerprint: its next run restores the loopback base.
echo "onion-up $ONION_KEYD_BASE" > "$PIDS/serverd.fp"
h_serverd() { curl -fsS -m 5 -o /dev/null "http://127.0.0.1:$SERVERD_PORT/health" 2>/dev/null; }
wait_up serverd h_serverd "$READY_TIMEOUT" "$pid"
[ "$(serverd_base)" = "$ONION_KEYD_BASE" ] || die "serverd did not take the onion base"

# (8) Reachable over Tor, as a client sees it.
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
