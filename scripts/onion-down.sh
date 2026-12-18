#!/usr/bin/env bash
# onion-down.sh: stop what scripts/onion-up.sh added (onion edge, attest, our
# Tor and the CONNECT shim). When our serverd still runs on the onion base, or
# is down (crash, reboot, stack-down.sh) with onion leases unsettled, the stack
# is first brought up on its loopback base, which also settles those leases;
# otherwise a stack that is down stays down. It exits 0 only once every onion
# lease is settled, so scripts/stack-up.sh works from then on.
# Only processes that match our pidfile, name and command line are signalled
# (deploy/local/stack.lib.sh), never the system Tor or another.
# The onion keys (addresses), leaf and run/deploy/lunar-onion.json are kept.
# Runs on orbital-one only: scripts/ob 'bash scripts/onion-down.sh'.
set -euo pipefail

case "${1:-}" in
  '') ;;
  -h|--help) sed -n '2,11p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
  *) echo "usage: onion-down.sh" >&2; exit 2 ;;
esac
[ "$(uname -s)" = Linux ] || { echo "onion-down.sh runs on orbital-one only (scripts/ob 'bash scripts/onion-down.sh')" >&2; exit 1; }

# shellcheck source=onion-up.sh
source "$(dirname "$0")/onion-up.sh" # layout and helpers only

# serverd first: on the loopback base it needs neither the shim nor the onion
# edge. The onion side stops before the wait, so no onion client asks for a
# lease that its manifest would refuse.
leases=$(foreign_leases "$LOOPBACK_KEYD_BASE") \
  || { echo "[onion-down] cannot read serverd's leases; nothing was stopped" >&2; exit 1; }
if [[ "$(serverd_base || true)" == *.onion ]] || [ "${leases%% *}" != 0 ]; then
  if ! loopback_stack_up; then
    echo "[onion-down] serverd did not come up on its loopback base; the onion side was left as it is." >&2
    echo "[onion-down] ${leases%% *} onion lease(s) are unsettled: run scripts/onion-up.sh, then retry (before their settlement deadline)" >&2
    exit 1
  fi
fi
for n in onion-edge onion-attest onion-tor onion-shim; do
  stop_component "$n"
done
if ! wait_settled "$LOOPBACK_KEYD_BASE"; then
  echo "[onion-down] the onion services are down, but leave serverd running and run this again; see run/logs/serverd.log" >&2
  exit 1
fi
echo "[onion-down] onion services are down (keys kept in run/onion)"
