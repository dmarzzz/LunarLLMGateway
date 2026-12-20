# shellcheck shell=bash disable=SC2034 # also sourced by the two integration suites
# scripts/lib/e2e-common.sh: shared helpers for both e2e paths. Sourced (not
# run) after ROOT is set; it sources deploy/local/stack.lib.sh (and with it
# chain.env and stack.env) for the operator stack's ports and run/ layout.
#
# Everything the e2e user side owns lives under run/e2e/ or run/e2e-tor/. A process is "ours"
# only when its /proc/<pid>/comm is lunarproxy, zkapi-clientd or
# zkapi-walletd and its command line names a path under that directory; nothing
# else (the lunarproxy-* user services, ~/lunarproxy, other users) is ever
# signalled.

# shellcheck source=../../deploy/local/stack.lib.sh
source "$ROOT/deploy/local/stack.lib.sh"

E2E=$RUN/e2e
LP_REPO=https://github.com/vbuterin/lunarproxy
LP_SRC=$E2E/lunarproxy          # upstream clone, kept between runs (never modified)
LP_BIN=$E2E/bin/lunarproxy
LP_HOME=$E2E/home               # HOME of lunarproxy and its children
LP_CONFIG=$E2E/lpconfig/config.json
LP_PIDFILE=$E2E/lunarproxy.pid
TRANSCRIPT=$E2E/transcript.log  # lunarproxy's stdout/stderr (no --verbose)
CLIENT_ENV=$E2E/client.env      # lunarproxy --env-file for the clientd children
ZK_PROFILE=$E2E/zkapi           # zkapi-clientd --config-dir
RESULTS=$E2E/results            # JSON results of the client checks (no request bodies)

LP_LISTEN=127.0.0.1:18730       # lunarproxy's OpenAI-compatible API
ZK_PORT=18731                   # zkapi-clientd serve (lunarproxy --zkapi-port)
WALLET_PORT=18732               # zkapi-walletd (the profile's zkapi.client_url)
MODEL=qwen2.5:7b
RPC=http://127.0.0.1:$ANVIL_PORT

# Results, printed by e2e_summary: one row per check.
E2E_NAMES=()
E2E_RESULTS=()
E2E_DETAILS=()

e2e_log() { echo "[e2e] $*"; }

# record NAME RESULT DETAIL: RESULT is PASS, FAIL or SKIP; a check recorded
# twice keeps its last result.
record() {
  local i
  for i in "${!E2E_NAMES[@]}"; do
    if [ "${E2E_NAMES[$i]}" = "$1" ]; then
      E2E_RESULTS[i]=$2
      E2E_DETAILS[i]=$3
      e2e_log "$2 $1: $3"
      return 0
    fi
  done
  E2E_NAMES+=("$1")
  E2E_RESULTS+=("$2")
  E2E_DETAILS+=("$3")
  e2e_log "$2 $1: $3"
}
pass() { record "$1" PASS "$2"; }
fail() { record "$1" FAIL "$2"; }

e2e_failed() {
  local r
  for r in "${E2E_RESULTS[@]}"; do
    [ "$r" = FAIL ] && return 0
  done
  return 1
}

# e2e_summary: the compact check | result | detail table.
e2e_summary() {
  local i
  echo
  printf '%-20s | %-6s | %s\n' check result detail
  printf '%-20s-+-%-6s-+-%s\n' "--------------------" "------" "--------------------------------------------"
  for i in "${!E2E_NAMES[@]}"; do
    printf '%-20s | %-6s | %s\n' "${E2E_NAMES[$i]}" "${E2E_RESULTS[$i]}" "${E2E_DETAILS[$i]}"
  done
}

# wait_for TIMEOUT CMD...: run CMD every second until it succeeds or TIMEOUT
# seconds pass.
wait_for() {
  local deadline=$((SECONDS + $1))
  shift
  while :; do
    "$@" && return 0
    [ "$SECONDS" -ge "$deadline" ] && return 1
    sleep 1
  done
}

# own_pids: live processes of ours (see the header).
own_pids() {
  local d pid comm cmdline
  for d in /proc/[0-9]*; do
    pid=${d#/proc/}
    [ "$pid" = "$$" ] && continue
    comm=$(cat "$d/comm" 2>/dev/null) || continue
    case "$comm" in lunarproxy | zkapi-clientd | zkapi-walletd) ;; *) continue ;; esac
    cmdline=$(tr '\0' ' ' < "$d/cmdline" 2>/dev/null) || continue
    [[ "$cmdline" == *"$E2E/"* ]] && echo "$pid"
  done
  return 0
}

# kill_own: SIGINT lunarproxy from the pidfile (it stops its own children),
# then TERM and finally KILL whatever of ours is left.
kill_own() {
  local pid pids _
  if [ -f "$LP_PIDFILE" ]; then
    pid=$(tr -dc '0-9' < "$LP_PIDFILE")
    if [ -n "$pid" ] && [ "$(cat "/proc/$pid/comm" 2>/dev/null)" = lunarproxy ] \
      && tr '\0' ' ' < "/proc/$pid/cmdline" 2>/dev/null | grep -qF "$LP_BIN"; then
      kill -INT "$pid" 2>/dev/null || true
      for _ in $(seq 150); do
        kill -0 "$pid" 2>/dev/null || break
        sleep 0.1
      done
    fi
    rm -f "$LP_PIDFILE"
  fi
  pids=$(own_pids)
  [ -n "$pids" ] || return 0
  # shellcheck disable=SC2086
  kill -TERM $pids 2>/dev/null || true
  for _ in $(seq 100); do
    pids=$(own_pids)
    [ -n "$pids" ] || return 0
    sleep 0.1
  done
  # shellcheck disable=SC2086
  kill -KILL $pids 2>/dev/null || true
  sleep 0.5
  return 0
}

# walletd_get PATH: GET from the e2e wallet companion with the profile's
# bridge token (sent from a header file, never on argv).
walletd_get() {
  local hdr rc=0
  hdr=$(mktemp "$E2E/.hdr.XXXXXX")
  jq -r '"Authorization: Bearer " + .zkapi.bridge_token' "$ZK_PROFILE/config.json" > "$hdr"
  curl -fsS -m 10 -H @"$hdr" "http://127.0.0.1:$WALLET_PORT$1" || rc=$?
  rm -f "$hdr"
  return "$rc"
}

# private_balance_gwei: the wallet's current private balance (gwei).
private_balance_gwei() {
  walletd_get /wallet/status | jq -er '.note.current_balance | select(type == "number") | floor'
}

# stop RESULT-NAME DETAIL: record a failure that makes the rest meaningless.
stop() {
  fail "$1" "$2"
  exit 1
}

# Record any existing lunarproxy services so the test can verify they survived.
host_services() {
  local u
  for u in lunarproxy-direct lunarproxy-ollama; do
    printf '%s=%s ' "$u" "$(systemctl --user show -p MainPID --value "$u.service" 2>/dev/null || echo none)"
  done
}

lp() {
  env HOME="$LP_HOME" XDG_RUNTIME_DIR="$LP_HOME/run" LUNARPROXY_CONFIG="$LP_CONFIG" "$LP_BIN" "$@"
}
lp_bg() {
  (
    exec env HOME="$LP_HOME" XDG_RUNTIME_DIR="$LP_HOME/run" LUNARPROXY_CONFIG="$LP_CONFIG" setsid "$LP_BIN" "$@"
  ) >> "$TRANSCRIPT" 2>&1 < /dev/null &
}

banner_address() { sed -n 's/^  address: \(0x[0-9a-fA-F]\{40\}\)$/\1/p' "$TRANSCRIPT" | tail -1; }

CLIENT=$ROOT/scripts/lib/e2e_client.py
LIVE_DB=$RUN/zkapi/server.db
watch_pid=
REPLIES=()

# Only include rows created by this run. No one else may pay during a test.
start_watcher() {
  E2E_CANARY="e2e-$(python3 -c 'import uuid; print(uuid.uuid4())')"
  export E2E_CANARY
  LEASE_START=$(python3 - "$LIVE_DB" <<'PY'
import sqlite3, sys
db = sqlite3.connect(f"file:{sys.argv[1]}?mode=ro", uri=True)
print(db.execute("SELECT COALESCE(MAX(rowid), 0) FROM openrouter_leases").fetchone()[0])
PY
)
  python3 "$CLIENT" keyd-watch --keyd "http://127.0.0.1:$KEYD_PORT" --keyd-env "$RUN/secrets/keyd.env" \
    --server-db "$LIVE_DB" --after "$LEASE_START" --out "$RESULTS/keyd_usage.json" \
    --stop-file "$RESULTS/keyd_watch.stop" --timeout 3600 &
  watch_pid=$!
}

stop_watcher() {
  [ -n "$watch_pid" ] || return 0
  sleep 1 # let the last completion settle in keyd before taking the final sample
  touch "$RESULTS/keyd_watch.stop"
  wait "$watch_pid" || fail keyd-watch "could not read key usage"
  watch_pid=
}

check_client() {
  local name=$1
  shift
  if python3 "$CLIENT" "$@" --url "http://$LP_LISTEN" --model "$MODEL" > "$RESULTS/$name.json" 2>"$RESULTS/$name.err"; then
    if [ "$1" != capprobe ]; then REPLIES+=("$RESULTS/$name.json"); fi
    pass "$name" "$(jq -r '"HTTP \(.status), \(.elapsed_ms) ms"' "$RESULTS/$name.json")"
  else
    fail "$name" "$(cat "$RESULTS/$name.err")"
  fi
}

check_settlement() {
  local out=$RESULTS/settlement.json
  e2e_log "waiting for settlement (up to 600s)"
  if python3 "$ROOT/tests/e2e/assert_settlement.py" --timeout 600 --after "$LEASE_START" \
    --server-db "$LIVE_DB" --profile "$ZK_PROFILE" --wallet "http://127.0.0.1:$WALLET_PORT" \
    --keyd-usage "$RESULTS/keyd_usage.json" --b0 "$B0" --charge-floor "$REQUEST_CHARGE_CAP" \
    --replies "${REPLIES[@]}" > "$out" 2>"$RESULTS/settlement.err"; then
    pass keyd-usage "$(jq -r '"\(.usage_nano_usd) nano-USD from reported tokens, key limit $\(.leases[0].limit_usd)"' "$out")"
    pass settlement "$(jq -r '"\(.lease_count) leases, \(.leases[0].bound_gwei) gwei authorized per lease, \(.charge_total_gwei) gwei charged in total"' "$out")"
    pass balance-delta "$(jq -r '"B0 \(.b0_gwei) - B1 \(.b1_gwei) = \(.balance_delta_gwei) gwei"' "$out")"
  else
    fail settlement "$(cat "$RESULTS/settlement.err")"
    fail balance-delta "not verified (settlement failed)"
  fi
}

withdraw() {
  (
    set -a
    # shellcheck source=/dev/null
    . "$CLIENT_ENV"
    set +a
    env HOME="$LP_HOME" timeout 900 "$RUN/bin/zkapi-clientd" --config-dir "$ZK_PROFILE" withdraw "$@" < /dev/null
  )
}

# The pinned client waits for finality on approval. The fee top-up stays
# outside the private balance, so the recipient must get the full remainder.
check_withdrawal() {
  local dest id remaining before received
  e2e_failed && return 0
  remaining=$(jq -er 'select(.ok) | .b1_gwei | select(. > 0)' "$RESULTS/settlement.json")
  dest=$(cast wallet new --json | jq -er '.[0].address')
  before=$(cast balance --rpc-url "$RPC" "$dest")
  [ "$before" = 0 ] || { fail withdraw-drill "destination already funded"; return; }
  cast send --rpc-url "$RPC" --mnemonic "$ANVIL_MNEMONIC" --mnemonic-index 1 "$FUND_ADDR" \
    --value 0.05ether >> "$E2E/fund.log" 2>&1 || { fail withdraw-drill "could not fund the signing address"; return; }
  withdraw --to "$dest" --fees wallet > "$E2E/withdraw-quote.log" 2>&1 \
    || { fail withdraw-drill "quote failed (see $E2E/withdraw-quote.log)"; return; }
  id=$(sed -n 's/.*--approve \([^ ]*\)$/\1/p' "$E2E/withdraw-quote.log" | tail -1)
  [ -n "$id" ] || { fail withdraw-drill "the quote offered no approval"; return; }
  withdraw --approve "$id" > "$E2E/withdraw.log" 2>&1 \
    || { fail withdraw-drill "approval failed (see $E2E/withdraw.log)"; return; }
  grep -q '^complete:' "$E2E/withdraw.log" || { fail withdraw-drill "client did not confirm completion"; return; }
  received=$(cast balance --rpc-url "$RPC" "$dest")
  [ "$received" = "${remaining}000000000" ] \
    || { fail withdraw-drill "received $received wei, expected $remaining gwei"; return; }
  pass withdraw-drill "full balance ($(cast from-wei "$received") ETH) reached fresh ${dest:0:10}…"
}

# A single scan must find the planted control and no other plaintext copy.
# Files that vanish during the scan are temporary files of the live stack.
check_canary() {
  local control=$E2E/canary-control errors=$RESULTS/scan.err hits
  printf 'control %s\n' "$E2E_CANARY" > "$control"
  : > "$errors"
  hits=$(LC_ALL=C find "$RUN" -path "$LP_SRC" -prune -o -type f -print0 2>> "$errors" \
    | LC_ALL=C xargs -0 -r grep -laF -e "$E2E_CANARY" -- 2>> "$errors" | grep -vxF "$TRANSCRIPT" || true)
  rm -f "$control"
  if [ "${#E2E_CANARY}" -lt 40 ] || [ "$hits" != "$control" ]; then
    fail no-prompt-logging "expected the control file alone, found: $hits"
  elif grep -qv ': No such file or directory$' "$errors"; then
    fail no-prompt-logging "could not scan every file, see $errors"
  else
    pass no-prompt-logging "only control matched under run/ (clone and test transcript excluded)"
  fi
}
