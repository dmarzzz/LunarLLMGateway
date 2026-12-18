#!/usr/bin/env bash
# chain-down.sh: stop the local anvil that scripts/chain-up.sh started.
# It acts only on the PID in run/anvil.pid, and only when that process is
# anvil listening on our ANVIL_PORT; any other process is left alone.
# Exits 0 when the chain is already down. The chain state survives in
# run/chain/anvil-state.json (anvil dumps it on exit).
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
PIDFILE=$ROOT/run/anvil.pid
# shellcheck source=../deploy/local/chain.env
source "$ROOT/deploy/local/chain.env"

if [ ! -f "$PIDFILE" ]; then
  echo "[chain-down] not running (no pidfile)"
  exit 0
fi
pid=$(tr -dc '0-9' < "$PIDFILE")
if [ -z "$pid" ] || ! kill -0 "$pid" 2>/dev/null; then
  echo "[chain-down] stale pidfile; removing it"
  rm -f "$PIDFILE"
  exit 0
fi
comm=$(cat "/proc/$pid/comm" 2>/dev/null || true)
cmdline=$(tr '\0' ' ' < "/proc/$pid/cmdline" 2>/dev/null || true)
if [ "$comm" != anvil ] || [[ " $cmdline " != *" --port $ANVIL_PORT "* ]]; then
  echo "[chain-down] PID $pid is not our anvil on port $ANVIL_PORT ($comm); removing the stale pidfile only"
  rm -f "$PIDFILE"
  exit 0
fi
kill -TERM "$pid"
for _ in $(seq 100); do
  kill -0 "$pid" 2>/dev/null || break
  sleep 0.1
done
if kill -0 "$pid" 2>/dev/null; then
  echo "[chain-down] anvil $pid ignored TERM; sending KILL" >&2
  kill -KILL "$pid" 2>/dev/null || true
  sleep 0.2
fi
rm -f "$PIDFILE"
echo "[chain-down] stopped anvil $pid"
