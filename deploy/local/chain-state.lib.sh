# deploy/local/chain-state.lib.sh: a last complete copy of anvil's state file.
# Sourced (not run) by scripts/chain-up.sh and scripts/supervise.sh.
#
# anvil rewrites run/chain/anvil-state.json in place every few seconds. When
# the machine loses power during a write, the file is left empty or cut short,
# and the chain and its vault cannot be started again. supervise.sh therefore
# keeps the last copy that parsed, FILE.good, and chain-up.sh puts it back when
# the state file itself does not parse. The copy can be up to
# CHAIN_STATE_KEEP_SECONDS old, so the blocks after it are lost, as the blocks
# since anvil's last write are lost on any crash.

CHAIN_STATE_KEEP_SECONDS=${CHAIN_STATE_KEEP_SECONDS:-60}

# chain_state_ok FILE: the file holds one whole JSON object.
chain_state_ok() {
  [ -s "$1" ] && jq -e 'type == "object"' "$1" >/dev/null 2>&1
}

# chain_state_keep FILE: copy a whole state file to FILE.good. The copy is
# checked, not the original, because anvil may write while we read. It is on
# disk before it takes the name, so a power cut leaves the old or the new copy.
chain_state_keep() {
  local state=$1 tmp=$1.good.tmp
  [ -s "$state" ] || return 0
  cp "$state" "$tmp" 2>/dev/null || return 0
  if chain_state_ok "$tmp" && sync "$tmp" 2>/dev/null; then
    mv "$tmp" "$state.good"
  else
    rm -f "$tmp"
  fi
}

# chain_state_restore FILE: when FILE does not parse and FILE.good does, set
# the broken file aside as FILE.broken and put the copy in its place. Returns 0
# only when it restored.
chain_state_restore() {
  local state=$1
  chain_state_ok "$state" && return 1
  chain_state_ok "$state.good" || return 1
  [ ! -e "$state" ] || mv "$state" "$state.broken"
  cp "$state.good" "$state"
}
