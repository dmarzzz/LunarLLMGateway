# scripts/lib/e2e-common.sh: shared helpers of scripts/e2e.sh. Sourced (not
# run) after ROOT is set; it sources deploy/local/stack.lib.sh (and with it
# chain.env and stack.env) for the operator stack's ports and run/ layout.
#
# Everything the e2e user side owns lives under run/e2e/. A process is "ours"
# only when its /proc/<pid>/comm is lunarproxy, zkapi-clientd or
# zkapi-walletd and its command line names a path under run/e2e/; nothing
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
skip() { record "$1" SKIP "$2"; }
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
