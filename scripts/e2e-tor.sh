#!/usr/bin/env bash
# e2e-tor.sh: the e2e chat and payment with the client on Tor. Needs a stack
# published by scripts/onion-up.sh; then, under run/e2e-tor/: lunar-verify
# against keyd's onion (and a negative control), stock lunarproxy with
# --transport tor and our zkapi-clientd with relay tor:// and
# run/deploy/lunar-onion.json. Deposit, time a chat, two exact repeats and
# a separate streamed conversation. Check charges, settlement, full withdrawal
# and prompt logging. A sampler checks observed sockets against SOCKS and IPC.
# Prints a check | result | detail table; exits non-zero on any FAIL.
# Ports: 18740 (lunarproxy), 18741 (clientd), 18742 (walletd). SOCKS: the box's
# system Tor (127.0.0.1:9050), else ours (18756); E2E_TOR_SOCKS overrides it.
# The onion stack is left running; the client processes are stopped.
# Run while nobody else pays, as concurrent leases count toward this test.
# --against-running tests active systemd services without restarting them.
# --crash-test kills serverd with a lease open on an isolated manual stack,
# then checks recovery with onion-up.sh. The two flags are mutually exclusive.
set -euo pipefail
umask 077

ROOT=$(cd "$(dirname "$0")/.." && pwd)
# shellcheck source=lib/e2e-common.sh
source "$ROOT/scripts/lib/e2e-common.sh"
# shellcheck source=onion-up.sh
source "$ROOT/scripts/onion-up.sh" # layout and helpers only

# Our own user side: e2e-common.sh's paths and ports, moved to run/e2e-tor.
# LP_SRC stays e2e.sh's clone of upstream (read only here).
E2E=$RUN/e2e-tor
LP_BIN=$E2E/bin/lunarproxy
LP_HOME=$E2E/home
LP_CONFIG=$E2E/lpconfig/config.json
LP_PIDFILE=$E2E/lunarproxy.pid
TRANSCRIPT=$E2E/transcript.log
CLIENT_ENV=$E2E/client.env
ZK_PROFILE=$E2E/zkapi
RESULTS=$E2E/results
LP_PORT=18740
LP_LISTEN=127.0.0.1:$LP_PORT
ZK_PORT=18741
WALLET_PORT=18742

against_running=
crash_test=
case "$*" in
  '') ;;
  --against-running) against_running=1 ;;
  --crash-test) crash_test=1 ;;
  -h|--help) sed -n '2,/^set -euo/{ /^#/s/^# \{0,1\}//p; }' "$0"; exit 0 ;;
  *) echo "usage: e2e-tor.sh [--against-running | --crash-test]" >&2; exit 2 ;;
esac
if [ "$(uname -s)" != Linux ]; then
  echo "e2e-tor.sh requires Linux" >&2
  exit 1
fi
for t in go git curl jq cast python3 setsid ss timeout grep; do
  command -v "$t" >/dev/null 2>&1 || { echo "[e2e] missing on PATH: $t" >&2; exit 1; }
done

T0=$SECONDS
sampler_pid=

stop_sampler() {
  [ -n "$sampler_pid" ] || return 0
  kill -TERM "$sampler_pid" 2>/dev/null || true
  wait "$sampler_pid" 2>/dev/null || true
  sampler_pid=
}

finish() {
  local rc=$?
  trap - EXIT
  set +e
  stop_watcher
  stop_sampler
  kill_own
  rm -f "$E2E"/.hdr.* "$E2E/canary-control"
  if [ "$rc" != 0 ] && ! e2e_failed; then
    fail aborted "e2e-tor.sh stopped early (exit $rc) at ${E2E_ERR:-an unknown command}"
  fi
  e2e_summary
  echo "[e2e] $((SECONDS - T0))s; transcript: run/e2e-tor/transcript.log; onion stack left running"
  if e2e_failed; then exit 1; fi
  exit 0
}
trap finish EXIT
trap 'exit 130' INT TERM
E2E_ERR=
trap 'E2E_ERR="line $LINENO: $BASH_COMMAND"' ERR
set -E

HOST_BEFORE=$(host_services)

# (1) The onion stack, as onion-up.sh or the services left it.
UNITS=(lunargw-stack.service lunargw-onion.service)
unit_active() { systemctl --user is-active --quiet "$1"; }
if [ -n "$against_running" ]; then
  for u in "${UNITS[@]}"; do
    unit_active "$u" || stop services "$u is not active"
  done
  pass services "${UNITS[*]} active"
else
  for u in "${UNITS[@]}"; do
    ! unit_active "$u" || stop services "$u is active and would fight onion-up.sh: use --against-running"
  done
fi
for c in "${ONION_COMPONENTS[@]}" "${STACK_COMPONENTS[@]}"; do
  our_pid "$c" >/dev/null || stop onion-stack "$c is not running: run scripts/onion-up.sh"
done
[ -s "$ONION_MANIFEST" ] || stop onion-stack "no lunar-onion.json: run scripts/onion-up.sh"
for f in deployment_id chain_id contract_address deploy_block; do
  [ "$(jq -r ".$f" "$ONION_MANIFEST")" = "$(jq -r ".$f" "$RUN/deploy/lunar.json")" ] \
    || stop onion-stack "lunar-onion.json is for another deployment ($f): run scripts/onion-up.sh"
done
H_KEYD=$(onion_host keyd)
[ "$(serverd_base)" = "https://$H_KEYD/v1" ] || stop onion-stack "serverd's base is not keyd's onion: run scripts/onion-up.sh"

# A clean user side: a wallet profile pins the manifest's bytes.
mkdir -p "$E2E"
kill_own
find "$E2E" -mindepth 1 -maxdepth 1 -exec rm -rf {} +
mkdir -p "$E2E/bin" "$LP_HOME/run" "$(dirname "$LP_CONFIG")" "$RESULTS"
for p in "$LP_PORT" "$ZK_PORT" "$WALLET_PORT"; do
  port_listening "$p" && stop client-ports "127.0.0.1:$p is held by another process"
done

# (2) The SOCKS address; polling through it also warms its descriptor cache.
if [ -n "${E2E_TOR_SOCKS:-}" ]; then
  [[ "$E2E_TOR_SOCKS" =~ ^127\.0\.0\.1:[0-9]+$ ]] || stop onion-reachable "E2E_TOR_SOCKS must be 127.0.0.1:PORT"
  candidates=("$E2E_TOR_SOCKS")
else
  candidates=("$SYSTEM_TOR_SOCKS" "127.0.0.1:$ONION_SOCKS_PORT")
fi
wait_onions 300 "${candidates[@]}" || stop onion-reachable "no answer over Tor: $ONION_REACH_ERR"
SOCKS=$ONION_SOCKS
e2e_log "SOCKS address: $SOCKS"
pass onion-reachable "rpc, server and keyd onions answer through $SOCKS"

# (3) Attestation over Tor: keyd's onion key is bound to this manifest.
verify_onion() { # ROLE: the onion whose public key is expected
  HTTPS_PROXY=socks5://$SOCKS NO_PROXY='' "$RUN/bin/lunar-verify" --url "https://$H_KEYD" \
    --onion-pubkey "$ONION/hs-$1/hs_ed25519_public_key" --manifest "$ONION_MANIFEST" --ca "$RUN/ca/ca.crt" \
    --mock-pubkey "$(cat "$ONION/mock-pubkey")" --timeout 180s
}
if verify_onion keyd > "$RESULTS/verify.txt" 2>&1; then
  pass attestation "lunar-verify over Tor: $(sed -n 's/^RESULT: //p' "$RESULTS/verify.txt")"
else
  cat "$RESULTS/verify.txt" >&2
  fail attestation "lunar-verify failed: $(grep '^FAIL' "$RESULTS/verify.txt" | tr '\n' ' ')"
fi
# Another onion's key must fail on the key binding alone.
if verify_onion rpc > "$RESULTS/verify-negative.txt" 2>&1; then
  fail attestation-control "lunar-verify accepted another onion's public key"
elif [ "$(grep '^FAIL' "$RESULTS/verify-negative.txt" | awk '{print $2}')" = endpoint-key ] \
  && grep -q '^FAIL endpoint-key .*onion_pubkey_sha256' "$RESULTS/verify-negative.txt"; then
  pass attestation-control "another onion's key is refused, on the key binding only"
else
  fail attestation-control "refused for another reason: $(grep '^FAIL' "$RESULTS/verify-negative.txt" | tr '\n' ' ')"
fi

# (4) Stock lunarproxy, from e2e.sh's clone.
[ -d "$LP_SRC/.git" ] || git clone -q "$LP_REPO" "$LP_SRC" || stop lunarproxy-upstream "git clone $LP_REPO failed"
[ -z "$(git -C "$LP_SRC" status --porcelain)" ] || stop lunarproxy-upstream "the clone run/e2e/lunarproxy is modified"
(cd "$LP_SRC" && go build -o "$LP_BIN" .) || stop lunarproxy-upstream "go build failed"
pass lunarproxy-upstream "$(git -C "$LP_SRC" remote get-url origin) @ $(git -C "$LP_SRC" rev-parse --short=12 HEAD), unmodified"

# (5) For chat and withdrawal separately, sample the sockets of the client
# processes (same rule as own_pids, in one process to keep up 5 Hz).
cat > "$E2E/sampler.py" <<'PY'
"""sampler.py E2E_DIR OUT: every 0.2 s, record the distinct TCP and UDP
sockets of lunarproxy, zkapi-clientd and zkapi-walletd processes under
E2E_DIR. A connection accepted on one of their own listeners is inbound; one
made to such a listener (the companion's CONNECT bridge has a random port) is
local IPC, written as "own listener"."""
import re
import signal
import subprocess
import sys
import time

E2E, OUT = sys.argv[1] + "/", sys.argv[2]
USER = re.compile(r'\("([^"]+)",pid=(\d+),')
seen, listening, samples, running = set(), set(), 0, True


def stop(*_):
    global running
    running = False


def ours(comm, pid):
    if comm not in ("lunarproxy", "zkapi-clientd", "zkapi-walletd"):
        return False
    try:
        with open(f"/proc/{pid}/cmdline", "rb") as f:
            return E2E in f.read().replace(b"\0", b" ").decode("utf-8", "replace")
    except OSError:
        return False


def save():
    lines = set()
    for comm, proto, local, peer in seen:
        host, port = peer.rsplit(":", 1)
        if local in listening:
            lines.add(f"{comm} {proto} inbound {host}:*")
        elif peer in listening:
            lines.add(f"{comm} {proto} own-listener {host}:*")
        else:
            lines.add(f"{comm} {proto} outbound {peer}")
    with open(OUT, "w") as f:
        f.write(f"samples {samples}\n")
        f.writelines(line + "\n" for line in sorted(lines))


signal.signal(signal.SIGTERM, stop)
while running:
    t = time.monotonic()
    out = subprocess.run(["ss", "-tunapH"], capture_output=True, text=True).stdout
    hit = False
    for line in out.splitlines():
        field = line.split()
        if len(field) < 7:
            continue
        for comm, pid in USER.findall(line):
            if ours(comm, pid):
                hit = True
                if field[1] == "LISTEN":
                    listening.add(field[4])
                else:
                    seen.add((comm, field[0], field[4], field[5]))
    samples += hit
    time.sleep(max(0.0, 0.2 - (time.monotonic() - t)))
save()
PY
sample_peers() {
  python3 "$E2E/sampler.py" "$E2E" "$RESULTS/$1.txt" &
  sampler_pid=$!
}
sample_peers peers

# (6) The zkapi profile: the onion manifest, relay tor:// from the start.
# source: ZKAPI_PROOF_SETUP_DIR (not exported).
# shellcheck source=/dev/null
source "$RUN/zkapi.env"
{
  printf 'ZKAPI_DEPLOYMENT_MANIFEST=%s\n' "$ONION_MANIFEST"
  printf 'SSL_CERT_FILE=%s\n' "$RUN/ca/ca.crt"
} > "$CLIENT_ENV"
# config --setup saves the profile before it starts the wallet companion. The
# companion's default address (127.0.0.1:8790, no flag sets it) belongs to the
# host's lunarproxy-direct service here, so setup gets no companion binary: it
# ends right after saving, before it would contact that address. The profile
# then gets the real binary and its own companion port.
NO_WALLETD=$E2E/bin/no-walletd-during-setup
(
  set -a
  # shellcheck source=/dev/null
  . "$CLIENT_ENV"
  set +a
  exec env HOME="$LP_HOME" timeout 60 "$RUN/bin/zkapi-clientd" --config-dir "$ZK_PROFILE" config --setup --network mainnet \
    --relay-url "tor://$SOCKS" --listen "127.0.0.1:$ZK_PORT" --zkapi-binary "$NO_WALLETD" \
    --proof-setup-dir "$ZKAPI_PROOF_SETUP_DIR" --web-search=false
) > "$E2E/setup.log" 2>&1 < /dev/null || true
if ! grep -q 'zkapi-walletd companion is not installed' "$E2E/setup.log" || [ ! -s "$ZK_PROFILE/config.json" ]; then
  tail -n 20 "$E2E/setup.log" >&2
  stop profile "zkapi-clientd config --setup did not end after saving the profile"
fi
jq --arg u "http://127.0.0.1:$WALLET_PORT" --arg b "$RUN/bin/zkapi-walletd" \
  '.zkapi.client_url = $u | .zkapi.binary = $b' "$ZK_PROFILE/config.json" > "$ZK_PROFILE/config.json.tmp"
mv "$ZK_PROFILE/config.json.tmp" "$ZK_PROFILE/config.json"
lp config --transport tor --tor-addr "$SOCKS" --zkapi-mode mainnet --zkapi-bin "$RUN/bin/zkapi-clientd" \
  --zkapi-config-dir "$ZK_PROFILE" --zkapi-port "$ZK_PORT" --listen "$LP_LISTEN" \
  --env-file "$CLIENT_ENV" > "$E2E/lpconfig.log" 2>&1 || { cat "$E2E/lpconfig.log" >&2; stop profile "lunarproxy config failed"; }
# on_tor: both saved configurations route through SOCKS.
on_tor() {
  jq -e --arg r "tor://$SOCKS" '.relay_url == $r and .zkapi.network == "mainnet"' "$ZK_PROFILE/config.json" >/dev/null \
    && jq -e --arg a "$SOCKS" '.transport == "tor" and .tor_addr == $a' "$LP_CONFIG" >/dev/null
}
on_tor || stop profile "the saved profile or lunarproxy config is not on tor://$SOCKS"
pass profile "zkapi relay tor://$SOCKS, lunarproxy transport tor, manifest lunar-onion.json"

# (7) Deposit, as a user does it. A circuit can fail: deposit and start are
# each retried (at most 3 attempts, only when the process exited by itself).
# The funds are sent once. The wallet reads the chain with dozens of calls in
# sequence, each on its own circuit (3-5 s, a lost one 20 s and a retry), so
# the deposit takes 10 minutes and more.
DEPOSIT_TIMEOUT=1800
FUND_ADDR=
deposit_t=$SECONDS
deposited=
for attempt in 1 2 3; do
  lp_bg deposit zkapi
  deposit_pid=$!
  e2e_log "lunarproxy deposit zkapi, attempt $attempt (pid $deposit_pid)"
  while kill -0 "$deposit_pid" 2>/dev/null; do
    [ $((SECONDS - deposit_t)) -lt "$DEPOSIT_TIMEOUT" ] || { tail -n 20 "$TRANSCRIPT" >&2; stop funding "the deposit did not complete within ${DEPOSIT_TIMEOUT}s"; }
    if [ -z "$FUND_ADDR" ] && FUND_ADDR=$(banner_address) && [ -n "$FUND_ADDR" ]; then
      # Test tooling, not the client: the user's outside funds come from anvil
      # account 1, sent over loopback.
      cast send --rpc-url "$RPC" --mnemonic "$ANVIL_MNEMONIC" --mnemonic-index 1 "$FUND_ADDR" \
        --value 1ether > "$E2E/fund.log" 2>&1 || { cat "$E2E/fund.log" >&2; stop funding "cast send failed"; }
      e2e_log "sent 1 ETH to $FUND_ADDR; waiting for the deposit"
    fi
    sleep 1
  done
  deposit_rc=0
  wait "$deposit_pid" || deposit_rc=$?
  kill_own
  if [ "$deposit_rc" = 0 ] && grep -q '^== zkAPI deposit complete' "$TRANSCRIPT"; then
    deposited=1
    break
  fi
  e2e_log "deposit attempt $attempt exited early (rc $deposit_rc): $(grep -v '^$' "$TRANSCRIPT" | tail -1)"
done
[ -n "$deposited" ] || { tail -n 20 "$TRANSCRIPT" >&2; stop funding "lunarproxy deposit failed 3 times"; }
DEPOSIT_S=$((SECONDS - deposit_t))

# (8) lunarproxy start on the funded profile.
start_t=$SECONDS
started=
lp_alive() { kill -0 "$lp_pid" 2>/dev/null; }
is_serving() { grep -q '^zkapi: daemon ready' "$TRANSCRIPT" && curl -fsS -m 3 -o /dev/null "http://$LP_LISTEN/healthz" 2>/dev/null; }
for attempt in 1 2 3; do
  lp_bg start
  lp_pid=$!
  echo "$lp_pid" > "$LP_PIDFILE"
  e2e_log "lunarproxy start, attempt $attempt (pid $lp_pid)"
  while lp_alive; do
    if is_serving; then started=1; break; fi
    [ $((SECONDS - start_t)) -lt 600 ] || { tail -n 20 "$TRANSCRIPT" >&2; stop funding "lunarproxy start not ready within 600s"; }
    sleep 1
  done
  [ -z "$started" ] || break
  e2e_log "start attempt $attempt exited early: $(grep -v '^$' "$TRANSCRIPT" | tail -1)"
  kill_own
done
[ -n "$started" ] || { tail -n 20 "$TRANSCRIPT" >&2; stop funding "lunarproxy start failed 3 times"; }
START_S=$((SECONDS - start_t))
if ! grep -qF "transport: tor at $SOCKS" "$TRANSCRIPT" || ! on_tor; then
  stop funding "lunarproxy did not start on tor://$SOCKS"
fi
B0=
read_b0() { B0=$(private_balance_gwei 2>/dev/null); }
wait_for 60 read_b0 || stop funding "the wallet reports no private balance"
[ "$B0" -gt 0 ] || stop funding "the private balance is 0 after the deposit"
pass funding "1 ETH deposited over Tor in ${DEPOSIT_S}s, serving after ${START_S}s; B0 = $B0 gwei"

# (9) Separate repeated requests from the stream with a new conversation.
start_watcher
check_client first-chat chat
check_client repeat-1 chat
check_client repeat-2 chat
check_client new-stream stream
stop_sampler
stop_watcher
if e2e_failed; then stop latency "a check failed before latency reporting"; fi
jq -s --arg socks "$SOCKS" --argjson deposit "$DEPOSIT_S" --argjson start "$START_S" \
  '{socks: $socks, deposit_s: $deposit, start_s: $start, first_request_ms: .[0].elapsed_ms,
    repeated_request_ms: [.[1,2].elapsed_ms], new_stream_ms: .[3].elapsed_ms,
    new_stream_first_content_ms: .[3].first_content_ms}' \
  "$RESULTS"/{first-chat,repeat-1,repeat-2,new-stream}.json > "$RESULTS/latency.json"
pass latency "$(jq -r '"first \(.first_request_ms) ms, repeats \(.repeated_request_ms) ms, new stream \(.new_stream_first_content_ms) ms to content and \(.new_stream_ms) ms total"' "$RESULTS/latency.json")"

# (10) Where the client processes connected. Allowed are SOCKS and each other.
# Everything else fails: an operator port, the host's other services, a
# non-loopback peer, DNS.
check_peers() {
  local label=$1 file=$RESULTS/$2.txt samples to_socks bad
  samples=$(sed -n 's/^samples //p' "$file")
  to_socks=$(awk -v s="$SOCKS" '$3 == "outbound" && $4 == s {print $1}' "$file" | sort -u | tr '\n' ' ')
  bad=$(awk -v s="$SOCKS" '
    $1 == "samples" { next }
    $2 == "tcp" && $3 == "outbound" && $4 == s { next }
    $2 == "tcp" && $3 != "outbound" && $4 ~ /^(127\.[0-9.]+|\[::1\]|\[::ffff:127\.[0-9.]+\]):/ { next }
    { print }' "$file" | tr '\n' ';')
  if [ "${samples:-0}" -lt 50 ]; then
    fail "$label" "only ${samples:-0} samples of the client's sockets"
  elif [ -n "$bad" ]; then
    fail "$label" "client connections outside Tor: $bad"
  elif [ -z "$to_socks" ]; then
    fail "$label" "no client connection to $SOCKS was seen"
  else
    pass "$label" "$samples samples: ${to_socks% } -> $SOCKS; no other service or operator port, no non-loopback peer, no DNS"
  fi
  e2e_log "peers ($file)"
  sed 's/^/[e2e]   /' "$file"
}
check_peers no-loopback peers
e2e_log "note: sampling supplements the configuration checks; a connection shorter than 0.2 s can be missed."
e2e_log "note: client and host share this machine, so this shows neither anonymity nor network separation."

# (11) Only a dedicated crash drill may interrupt serverd.
if [ -n "$crash_test" ]; then
  e2e_failed && stop restart "earlier checks failed"
  open_leases=$(python3 - "$LIVE_DB" "$LEASE_START" <<'PY'
import sqlite3, sys
db = sqlite3.connect(f"file:{sys.argv[1]}?mode=ro", uri=True)
print(db.execute("SELECT count(*) FROM openrouter_leases WHERE rowid > ? AND status = 'active' "
                 "AND key_hash IS NOT NULL AND charge_basis IS NULL", (int(sys.argv[2]),)).fetchone()[0])
PY
)
  [ "$open_leases" -gt 0 ] || stop restart "no new active lease to recover"
  for u in "${UNITS[@]}"; do
    ! unit_active "$u" || stop restart "refusing to interrupt $u"
  done
  serverd_pid=$(our_pid serverd) || stop restart "serverd PID changed"
  kill -KILL "$serverd_pid"
  if ! bash "$ROOT/scripts/onion-up.sh" > "$RESULTS/restart.log" 2>&1; then
    tail -n 20 "$RESULTS/restart.log" >&2
    stop restart "onion-up.sh did not recover"
  fi
  [ "$(serverd_base)" = "https://$H_KEYD/v1" ] || stop restart "wrong inference URL"
  pass restart "restarted serverd with $open_leases active lease(s)"
fi
check_settlement
if ! e2e_failed; then
  sample_peers withdrawal
  check_withdrawal
  stop_sampler
  check_peers withdrawal-route withdrawal
fi

# (12) The host's lunarproxy services kept their processes.
kill_own
if [ "$(host_services)" = "$HOST_BEFORE" ]; then
  pass host-untouched "same main pids: $HOST_BEFORE"
else
  fail host-untouched "before: $HOST_BEFORE; after: $(host_services)"
fi
check_canary
