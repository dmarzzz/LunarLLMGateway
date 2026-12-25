#!/usr/bin/env bash
# supervise.sh stack|onion: the main process of the systemd user units
# lunargw-stack.service and lunargw-onion.service (deploy/local/systemd).
#   stack: build-zkapi.sh, chain-up.sh and stack-up.sh, then watches anvil and
#          the operator stack
#   onion: onion-up.sh, then watches our Tor, the onion edge, attest,
#          and serverd on the onion base
# It starts from a clean state, so every process is in its unit's cgroup. When
# a process is gone it runs the same scripts again, which restart only what is
# missing; when that fails it exits and systemd starts the unit again. On TERM
# it stops its processes in order. Onion keys stay in run/onion/hs-*, so the
# addresses survive restarts. chain-up.sh fails if the vault cannot be restored.
# Not for use by hand: systemctl --user restart lunargw-stack.service.
set -euo pipefail
# Job control: each script run below is its own process group, so that a stop
# can end it. The services it starts are in sessions of their own.
set -m
umask 077

# shellcheck source=onion-up.sh
source "$(dirname "$0")/onion-up.sh" # layout and helpers only
# shellcheck source=../deploy/local/chain-state.lib.sh
source "$ROOT/deploy/local/chain-state.lib.sh"

role=${1:-}
case "$role" in
  stack | onion) ;;
  *) echo "usage: supervise.sh stack|onion" >&2; exit 2 ;;
esac
# Only notify() speaks to systemd: Tor would report READY for the unit.
notify_socket=${NOTIFY_SOCKET:-}
unset NOTIFY_SOCKET
notify() { [ -z "$notify_socket" ] || NOTIFY_SOCKET=$notify_socket systemd-notify "$@"; }

log() { echo "[supervise $role] $*"; }

# The two units change the same stack (serverd above all), one at a time.
mkdir -p "$RUN" "$PIDS" "$LOGS"
exec 9> "$RUN/supervise.lock"

# run CMD...: in the background, so that a TERM is handled at once, and
# without the lock's descriptor, which the services would keep open.
job=
run() {
  local rc=0
  "$@" 9>&- &
  job=$!
  wait "$job" || rc=$?
  job=
  return "$rc"
}

anvil_alive() {
  local pid
  pid=$(tr -dc '0-9' < "$RUN/anvil.pid" 2>/dev/null) || return 1
  [ -n "$pid" ] && [ "$(cat "/proc/$pid/comm" 2>/dev/null)" = anvil ]
}

# missing_stack: the stack's dead processes, serverd last.
missing_stack() {
  local c
  anvil_alive || echo anvil
  for c in "${STACK_COMPONENTS[@]}"; do
    [ "$c" = serverd ] || our_pid "$c" >/dev/null || echo "$c"
  done
  our_pid serverd >/dev/null || echo serverd
}

# missing: what this unit has to repair now.
missing() {
  local gone c
  gone=$(missing_stack)
  if [ "$role" = stack ]; then
    # The onion unit owns serverd while it runs.
    if [ "$gone" = serverd ]; then
      case "$(systemctl --user is-active lunargw-onion.service || true)" in active | activating) return 0 ;; esac
    fi
    echo "$gone"
    return 0
  fi
  # The rest of the stack is the other unit's work, and comes first.
  [ -z "$gone" ] || [ "$gone" = serverd ] || return 0
  for c in "${ONION_COMPONENTS[@]}"; do
    our_pid "$c" >/dev/null || echo "$c"
  done
  [ "$(serverd_base || true)" = "https://$(onion_host keyd || true)/v1" ] || echo "serverd (onion base)"
}

up() {
  if [ "$role" = stack ]; then
    # Repairing a sibling must not switch a healthy onion serverd to loopback.
    run bash "$ROOT/scripts/chain-up.sh" &&
      run env LUNAR_INFERENCE_BASE="$(serverd_base || true)" bash "$ROOT/scripts/stack-up.sh"
  else
    run bash "$ROOT/scripts/onion-up.sh"
  fi
}

down() {
  local c
  if [ "$role" = stack ]; then
    bash "$ROOT/scripts/stack-down.sh" 9>&-
    bash "$ROOT/scripts/chain-down.sh" 9>&-
  else
    # The stack unit starts serverd again, on its loopback base.
    if [[ "$(serverd_base || true)" == *.onion/v1 ]]; then stop_component serverd; fi
    for c in onion-edge onion-attest onion-tor; do
      stop_component "$c"
    done
  fi
}

finish() {
  local rc=$?
  trap - EXIT
  trap '' TERM INT
  set +e
  notify --stopping
  [ -z "$job" ] || { kill -TERM -- "-$job"; wait "$job"; } 2>/dev/null
  flock -w 60 9 || log "the other unit is still busy; stopping anyway"
  down
  log "stopped (exit $rc)"
  exit "$rc"
}

flock 9
trap finish EXIT
trap 'exit 0' TERM INT
down
if [ "$role" = stack ]; then
  run bash "$ROOT/scripts/build-zkapi.sh" > "$LOGS/supervise-build.log" 2>&1 \
    || { tail -n 20 "$LOGS/supervise-build.log" >&2; log "build-zkapi.sh failed"; exit 1; }
fi
up || { log "start failed"; exit 1; }
flock -u 9
notify --ready --status="running"
log "running"

kept=$SECONDS
while :; do
  sleep 3
  flock -n 9 || continue
  # anvil's state file does not survive a power cut during a write; keep the
  # last copy that parsed (deploy/local/chain-state.lib.sh).
  if [ "$role" = stack ] && [ $((SECONDS - kept)) -ge "$CHAIN_STATE_KEEP_SECONDS" ]; then
    chain_state_keep "$RUN/chain/anvil-state.json"
    kept=$SECONDS
  fi
  gone=$(missing | tr '\n' ' ')
  if [ -n "${gone// /}" ]; then
    log "not running: $gone; repairing"
    up || { log "repair failed"; exit 1; }
    log "repaired"
  fi
  flock -u 9
done
