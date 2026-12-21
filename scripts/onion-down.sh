#!/usr/bin/env bash
# onion-down.sh: return a running serverd to loopback and stop our Tor,
# onion edge and attestation server. Leave stopped stacks down and keep keys.
set -euo pipefail

case "${1:-}" in
  '') ;;
  -h|--help) sed -n '2,3p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
  *) echo "usage: onion-down.sh" >&2; exit 2 ;;
esac
[ "$(uname -s)" = Linux ] || { echo "onion-down.sh requires Linux" >&2; exit 1; }

# shellcheck source=onion-up.sh
source "$(dirname "$0")/onion-up.sh" # layout and helpers only

if [[ "$(serverd_base || true)" == *.onion/v1 ]]; then
  unset LUNAR_INFERENCE_BASE
  bash "$ROOT/scripts/stack-up.sh"
fi
for n in onion-edge onion-attest onion-tor; do
  stop_component "$n"
done
echo "[onion-down] onion services are down (keys kept in run/onion)"
