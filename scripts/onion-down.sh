#!/usr/bin/env bash
# onion-down.sh: stop what scripts/onion-up.sh added (onion edge, attest, our
# Tor and the CONNECT shim). When our serverd still runs on the onion base,
# scripts/stack-up.sh first puts it back on its loopback base; a stack that is
# down stays down. Only processes that match our pidfile, name and command line
# are signalled (deploy/local/stack.lib.sh), never the system Tor or another.
# The onion keys (addresses), leaf and run/deploy/lunar-onion.json are kept.
# Exits 0 when everything is already down.
# Runs on orbital-one only: scripts/ob 'bash scripts/onion-down.sh'.
set -euo pipefail

case "${1:-}" in
  '') ;;
  -h|--help) sed -n '2,10p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
  *) echo "usage: onion-down.sh" >&2; exit 2 ;;
esac
[ "$(uname -s)" = Linux ] || { echo "onion-down.sh runs on orbital-one only (scripts/ob 'bash scripts/onion-down.sh')" >&2; exit 1; }

# shellcheck source=onion-up.sh
source "$(dirname "$0")/onion-up.sh" # layout and helpers only

# serverd reaches keyd through the shim and the onion edge, so it settles its
# onion leases and moves back before they stop.
if [[ "$(serverd_base || true)" == *.onion ]]; then
  if ! drain_leases "$LOOPBACK_KEYD_BASE"; then
    echo "[onion-down] nothing was stopped; if the onion edge or shim is dead, run scripts/onion-up.sh, then retry" >&2
    exit 1
  fi
  bash "$ROOT/scripts/stack-up.sh"
fi
for n in onion-edge onion-attest onion-tor onion-shim; do
  stop_component "$n"
done
echo "[onion-down] onion services are down (keys kept in run/onion)"
