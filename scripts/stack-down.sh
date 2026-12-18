#!/usr/bin/env bash
# stack-down.sh [NAME...]: stop the operator stack scripts/stack-up.sh started
# (edge, attest, serverd, keyd, challenger, signer, indexer, in that order), or
# only the named components. A process is signalled only when its run/pids
# pidfile names it and its comm and command line match the component
# (deploy/local/stack.lib.sh); a pidfile naming anything else is just removed.
# anvil (scripts/chain-down.sh) and Ollama are never touched. State under run/
# (databases, cursors, keys) is kept. Exits 0 when everything is already down.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
# shellcheck source=../deploy/local/stack.lib.sh
source "$ROOT/deploy/local/stack.lib.sh"

if [ "$#" -gt 0 ]; then
  names=("$@")
  for n in "${names[@]}"; do
    comm_of "$n" >/dev/null || { echo "stack-down.sh: unknown component '$n'" >&2; exit 2; }
  done
else
  names=()
  for ((i = ${#STACK_COMPONENTS[@]} - 1; i >= 0; i--)); do
    names+=("${STACK_COMPONENTS[$i]}")
  done
fi

for n in "${names[@]}"; do
  stop_component "$n"
done
[ "$#" -gt 0 ] || echo "[stack-down] operator stack is down (anvil untouched)"
