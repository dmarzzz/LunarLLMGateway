#!/usr/bin/env bash
# stack-status.sh: one line per operator stack component (anvil, indexer,
# signer, challenger, keyd, serverd, attest) and per public edge origin, with
# its pid from run/pids. Edge probes go over https with run/ca/ca.crt. The
# challenger's /health (alarms) and serverd's status field (ok or degraded)
# are informational; readiness is challenger /livez and serverd HTTP 200.
# Exits 1 when any component is unhealthy. Reads only; never signals anything.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
# shellcheck source=../deploy/local/stack.lib.sh
source "$ROOT/deploy/local/stack.lib.sh"
CA=$RUN/ca/ca.crt
RPC=http://127.0.0.1:$ANVIL_PORT

bad=0
TMP=$(mktemp)
trap 'rm -f "$TMP"' EXIT

# fetch URL [curl args...]: body into $TMP, HTTP status on stdout (000 on
# a connection failure).
fetch() {
  local url=$1
  shift
  curl -sS -m 5 -o "$TMP" -w '%{http_code}' "$@" "$url" 2>/dev/null || true
}

pid_note() {
  local pid
  if pid=$(our_pid "$1"); then
    echo "pid $pid"
  elif pid=$(pid_from_file "$1"); then
    echo "pidfile $pid not ours/alive"
  else
    echo "no pidfile"
  fi
}

line() { # line OK NAME DETAIL
  local mark=ok
  if [ "$1" != 0 ]; then
    mark=FAIL
    bad=1
  fi
  printf '%-4s %-22s %s\n' "$mark" "$2" "$3"
}

rpc_chain() { # rpc_chain URL [curl args...]
  local url=$1 code
  shift
  code=$(fetch "$url" -H 'content-type: application/json' \
    --data '{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}' "$@")
  [ "$code" = 200 ] || return 1
  local hex
  hex=$(jq -r '.result // empty' "$TMP" 2>/dev/null) || return 1
  [ -n "$hex" ] && [ "$((hex))" = "$CHAIN_ID" ]
}

# anvil
apid=$(tr -dc '0-9' < "$RUN/anvil.pid" 2>/dev/null || true)
if rpc_chain "$RPC"; then
  line 0 anvil "chain $CHAIN_ID on $RPC (pid ${apid:-?})"
else
  line 1 anvil "no chain $CHAIN_ID on $RPC (pid ${apid:-?})"
fi

# indexer
code=$(fetch "http://127.0.0.1:$INDEXER_PORT/health")
[ "$code" = 200 ] && rc=0 || rc=1
line "$rc" indexer "/health $code $(jq -c '{status,served_block,confirmed_block,lag_blocks}' "$TMP" 2>/dev/null || true) ($(pid_note indexer))"

# signer
code=$(fetch "http://127.0.0.1:$SIGNER_PORT/health")
want=$(sed -n 's/^SIGNER_ADDRESS=\(0x[0-9a-fA-F]\{40\}\)$/\1/p' "$RUN/secrets/signer.env" 2>/dev/null | tr 'A-F' 'a-f' || true)
sender=$(jq -r '.sender // empty' "$TMP" 2>/dev/null | tr 'A-F' 'a-f' || true)
[ "$code" = 200 ] && [ -n "$want" ] && [ "$sender" = "$want" ] && rc=0 || rc=1
line "$rc" signer "/health $code sender ${sender:-?} ($(pid_note signer))"

# challenger: /livez is readiness, /health carries alarms (informational).
code=$(fetch "http://127.0.0.1:$CHALLENGER_STATUS_PORT/livez")
[ "$code" = 200 ] && rc=0 || rc=1
hcode=$(fetch "http://127.0.0.1:$CHALLENGER_STATUS_PORT/health")
alarms=$(jq -c '.alarms // .status // empty' "$TMP" 2>/dev/null | head -c 200 || true)
line "$rc" challenger "/livez $code, /health $hcode ${alarms} ($(pid_note challenger))"

# keyd
code=$(fetch "http://127.0.0.1:$KEYD_PORT/healthz")
[ "$code" = 200 ] && rc=0 || rc=1
line "$rc" keyd "/healthz $code ($(pid_note keyd))"

# serverd: HTTP 200 is healthy; status ok or degraded is printed.
code=$(fetch "http://127.0.0.1:$SERVERD_PORT/health")
[ "$code" = 200 ] && rc=0 || rc=1
line "$rc" serverd "/health $code status $(jq -r '.status // "?"' "$TMP" 2>/dev/null || echo '?') ($(pid_note serverd))"

# attest
code=$(fetch "http://127.0.0.1:$ATTEST_PORT/attestation?nonce=$(openssl rand -hex 32)")
[ "$code" = 200 ] && rc=0 || rc=1
line "$rc" attest "/attestation $code ($(pid_note attest))"

# edge origins over TLS with the local CA.
edge_pid=$(pid_note edge)
edge_get() { # edge_get NAME URL
  local code
  code=$(fetch "$2" --cacert "$CA")
  [ "$code" = 200 ] && rc=0 || rc=1
  line "$rc" "$1" "$2 $code ($edge_pid)"
}
edge_get edge:config.json "https://127.0.0.1:$SERVERD_TLS_PORT/config.json"
edge_get edge:server/health "https://127.0.0.1:$SERVERD_TLS_PORT/health"
edge_get edge:indexer/health "https://127.0.0.1:$INDEXER_TLS_PORT/health"
edge_get edge:keyd/v1/models "https://127.0.0.1:$KEYD_TLS_PORT/v1/models"
edge_get edge:keyd/healthz "https://127.0.0.1:$KEYD_TLS_PORT/healthz"
edge_get edge:verifier/health "https://127.0.0.1:$VERIFIER_TLS_PORT/health"
if rpc_chain "https://127.0.0.1:$RPC_TLS_PORT" --cacert "$CA"; then
  line 0 edge:rpc "https://127.0.0.1:$RPC_TLS_PORT eth_chainId $CHAIN_ID ($edge_pid)"
else
  line 1 edge:rpc "https://127.0.0.1:$RPC_TLS_PORT eth_chainId failed ($edge_pid)"
fi
# The public RPC refuses anvil's admin calls (this one only reads).
code=$(fetch "https://127.0.0.1:$RPC_TLS_PORT" --cacert "$CA" -H 'content-type: application/json' \
  --data '{"jsonrpc":"2.0","id":1,"method":"anvil_nodeInfo","params":[]}')
[ "$code" = 200 ] && jq -e '.error.code == -32601 and (has("result") | not)' "$TMP" >/dev/null 2>&1 && rc=0 || rc=1
line "$rc" edge:rpc-admin "https://127.0.0.1:$RPC_TLS_PORT refuses anvil_nodeInfo ($edge_pid)"

if [ "$bad" = 0 ]; then
  echo "[stack-status] all components healthy"
else
  echo "[stack-status] some components are unhealthy" >&2
fi
exit "$bad"
