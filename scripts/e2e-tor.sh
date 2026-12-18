#!/usr/bin/env bash
# e2e-tor.sh: the e2e chat and payment with the client on Tor. Needs a stack
# published by scripts/onion-up.sh; then, under run/e2e-tor/: lunar-verify
# against keyd's onion (and a negative control), stock lunarproxy with
# --transport tor and our zkapi-clientd with relay tor:// and
# run/deploy/lunar-onion.json, a deposit, one first chat (proof, lease and
# inference over Tor) and three follow-ups with their latency, then serverd
# killed and recovered by onion-up.sh, and the exact settlement of this run's
# leases. A sampler records every connection of the client processes: they may
# only use the SOCKS port and each other.
# Prints a check | result | detail table; exits non-zero on any FAIL.
# Ports: 18740 (lunarproxy), 18741 (clientd), 18742 (walletd). SOCKS: the box's
# system Tor (127.0.0.1:9050), else ours (18756); E2E_TOR_SOCKS overrides it.
# The onion stack is left running; the client processes are stopped.
# --against-running: test the live systemd services (docs/OPERATING.md "Run as
# services") on their published onions. Nothing is started here, and after the
# kill the services have to bring serverd back by themselves. Run it while
# nobody else pays: leases that others open meanwhile count as this run's.
# Runs on orbital-one only: scripts/ob 'bash scripts/e2e-tor.sh [--against-running]'.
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
case "${1:-}" in
  '') ;;
  --against-running) against_running=1 ;;
  -h|--help) sed -n '2,19p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
  *) echo "usage: e2e-tor.sh [--against-running]" >&2; exit 2 ;;
esac
if [ "$(uname -s)" != Linux ]; then
  echo "e2e-tor.sh runs on orbital-one only (scripts/ob 'bash scripts/e2e-tor.sh')" >&2
  exit 1
fi
for t in go git curl jq cast python3 setsid ss timeout; do
  command -v "$t" >/dev/null 2>&1 || { echo "[e2e] missing on PATH: $t" >&2; exit 1; }
done

CLIENT=$ROOT/scripts/lib/e2e_client.py
LIVE_DB=$RUN/zkapi/server.db
RUN_DB=$E2E/leases.db # this run's leases only; deleted at the end
T0=$SECONDS
sampler_pid=
watch_pid=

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
  [ -d "$RESULTS" ] && touch "$RESULTS/keyd_watch.stop"
  [ -z "$watch_pid" ] || wait "$watch_pid" 2>/dev/null
  stop_sampler
  kill_own
  rm -f "$E2E"/.hdr.* "$RUN_DB"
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

# stop RESULT-NAME DETAIL: record a failure that makes the rest meaningless.
stop() {
  fail "$1" "$2"
  exit 1
}

# The host's own lunarproxy testbed (DESIGN.md: never touched).
host_services() {
  local u
  for u in lunarproxy-direct lunarproxy-ollama; do
    printf '%s=%s ' "$u" "$(systemctl --user show -p MainPID --value "$u.service" 2>/dev/null || echo none)"
  done
}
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
[ "$(serverd_base)" = "https://$H_KEYD" ] || stop onion-stack "serverd's base is not keyd's onion: run scripts/onion-up.sh"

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

# (5) From here to the last request, sample the sockets of the client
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
python3 "$E2E/sampler.py" "$E2E" "$RESULTS/peers.txt" &
sampler_pid=$!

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
  export HOME=$LP_HOME
  exec timeout 60 "$RUN/bin/zkapi-clientd" --config-dir "$ZK_PROFILE" config --setup --network mainnet \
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
lp() {
  env HOME="$LP_HOME" XDG_RUNTIME_DIR="$LP_HOME/run" LUNARPROXY_CONFIG="$LP_CONFIG" "$LP_BIN" "$@"
}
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

lp_bg() {
  (
    export HOME=$LP_HOME XDG_RUNTIME_DIR=$LP_HOME/run LUNARPROXY_CONFIG=$LP_CONFIG
    exec setsid "$LP_BIN" "$@"
  ) >> "$TRANSCRIPT" 2>&1 < /dev/null &
}

# (7) Deposit, as a user does it. A circuit can fail: deposit and start are
# each retried (at most 3 attempts, only when the process exited by itself).
# The funds are sent once. The wallet reads the chain with dozens of calls in
# sequence, each on its own circuit (3-5 s, a lost one 20 s and a retry), so
# the deposit takes 10 minutes and more.
DEPOSIT_TIMEOUT=1800
banner_address() { sed -n 's/^  address: \(0x[0-9a-fA-F]\{40\}\)$/\1/p' "$TRANSCRIPT" | tail -1; }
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

# (9) Requests. serverd's database keeps earlier runs' leases; the rows
# present now are not ours.
# run_leases OUT: copy this run's leases into a new database OUT and print
# "total finalized". Read-only on the live database.
run_leases() {
  python3 - "$LIVE_DB" "$RESULTS/leases-before.json" "$1" <<'PY'
import json, os, sqlite3, sys
live, before, out = sys.argv[1:]
src = sqlite3.connect(f"file:{live}?mode=ro", uri=True)
with open(before) as f:
    old = set(json.load(f))
cols = ["client_request_id", "key_hash", "status", "issued_at", "usage_usd", "charge_applied", "api_request_json"]
rows = [r for r in src.execute(f"SELECT {', '.join(cols)} FROM openrouter_leases") if r[0] not in old]
if os.path.exists(out):
    os.remove(out)
dst = sqlite3.connect(out)
dst.execute(f"CREATE TABLE openrouter_leases ({', '.join(cols)})")
dst.executemany(f"INSERT INTO openrouter_leases VALUES ({', '.join('?' * len(cols))})", rows)
dst.commit()
print(len(rows), sum(r[2] == "finalized" and r[5] is not None for r in rows))
PY
}
python3 - "$LIVE_DB" > "$RESULTS/leases-before.json" <<'PY'
import json, sqlite3, sys
db = sqlite3.connect(f"file:{sys.argv[1]}?mode=ro", uri=True)
print(json.dumps([r[0] for r in db.execute("SELECT client_request_id FROM openrouter_leases")]))
PY
E2E_CANARY="e2e-$(python3 -c 'import uuid; print(uuid.uuid4())')"
export E2E_CANARY
# keyd's view of the lease keys (operator side; settlement deletes a key).
python3 "$CLIENT" keyd-watch --keyd "http://127.0.0.1:$KEYD_PORT" --keyd-env "$RUN/secrets/keyd.env" \
  --server-db "$LIVE_DB" --out "$RESULTS/keyd_watch.json" --stop-file "$RESULTS/keyd_watch.stop" --timeout 3600 &
watch_pid=$!

# mono_ms: milliseconds since boot (monotonic, 10 ms resolution).
mono_ms() {
  local up
  read -r up _ < /proc/uptime
  echo $((10#${up/./} * 10))
}
# timed NAME JQ-DETAIL SUBCOMMAND ARGS...: one request; its wall time (to the
# end of the answer) goes to MS. A failed request is a FAIL, never retried.
timed() {
  local name=$1 detail=$2 out t rc=0
  shift 2
  t=$(mono_ms)
  out=$(python3 "$CLIENT" "$@" --url "http://$LP_LISTEN" --model "$MODEL" 2>"$RESULTS/$name.err") || rc=$?
  MS=$(($(mono_ms) - t))
  echo "$out" > "$RESULTS/$name.json"
  if [ "$rc" = 0 ]; then
    pass "$name" "$MS ms, $(jq -r "$detail" <<<"$out")"
  else
    fail "$name" "$MS ms, $(cat "$RESULTS/$name.err") $(jq -c 'del(.ok)' <<<"$out" 2>/dev/null)"
  fi
}
CHAT_DETAIL='"HTTP \(.status), model \(.model), \(.content_chars) chars"'
timed first-chat "$CHAT_DETAIL" chat
FIRST_MS=$MS
# The client reuses a key only when the conversation continues the previous
# one. The chats repeat the first one's messages, so they can; the stream is a
# new conversation and gets a fresh proof, lease and Tor identity.
timed follow-up-1 "$CHAT_DETAIL" chat
FOLLOW=("$MS")
timed follow-up-2 "$CHAT_DETAIL" chat
FOLLOW+=("$MS")
timed follow-up-3 '"stream (new conversation), HTTP \(.status), \(.chunks) chunks, [DONE]"' stream
FOLLOW+=("$MS")
stop_sampler
jq -n --argjson first "$FIRST_MS" --argjson follow "[$(IFS=,; echo "${FOLLOW[*]}")]" --arg socks "$SOCKS" \
  --argjson deposit "$DEPOSIT_S" --argjson start "$START_S" \
  '{socks: $socks, first_request_ms: $first, follow_up_ms: $follow,
    follow_up_kinds: ["chat, same conversation", "chat, same conversation", "stream, new conversation"],
    follow_up_median_ms: ($follow | sort | .[length / 2 | floor]), deposit_s: $deposit, start_s: $start}' \
  > "$RESULTS/latency.json"
if e2e_failed; then stop latency "a request failed; its time is not a latency"; fi
pass latency "first $FIRST_MS ms, follow-up median $(jq .follow_up_median_ms "$RESULTS/latency.json") ms (deposit ${DEPOSIT_S}s, start ${START_S}s)"

# (10) Where the client processes connected. Allowed are SOCKS and each other.
# Everything else fails: an operator port, the host's other services, a
# non-loopback peer, DNS.
samples=$(sed -n 's/^samples //p' "$RESULTS/peers.txt")
to_socks=$(awk -v s="$SOCKS" '$3 == "outbound" && $4 == s {print $1}' "$RESULTS/peers.txt" | sort -u | tr '\n' ' ')
bad=$(awk -v s="$SOCKS" '
  $1 == "samples" { next }
  $2 == "tcp" && $3 == "outbound" && $4 == s { next }
  $2 == "tcp" && $3 != "outbound" && $4 ~ /^(127\.[0-9.]+|\[::1\]|\[::ffff:127\.[0-9.]+\]):/ { next }
  { print }' "$RESULTS/peers.txt" | tr '\n' ';')
if [ "${samples:-0}" -lt 50 ]; then
  fail no-loopback "only ${samples:-0} samples of the client's sockets"
elif [ -n "$bad" ]; then
  fail no-loopback "client connections outside Tor: $bad"
elif [ -z "$to_socks" ]; then
  fail no-loopback "no client connection to $SOCKS was seen"
else
  pass no-loopback "$samples samples: ${to_socks% } -> $SOCKS; no other service or operator port, no non-loopback peer, no DNS"
fi
e2e_log "peers (run/e2e-tor/results/peers.txt):"
sed 's/^/[e2e]   /' "$RESULTS/peers.txt"
e2e_log "note: sampling supplements the configuration checks; a connection shorter than 0.2 s can be missed."
e2e_log "note: client and host share this machine, so this shows neither anonymity nor network separation."

# (11) Payment: this run's leases only.
sleep 2 # the last request's usage reaches keyd's poller
touch "$RESULTS/keyd_watch.stop"
wait "$watch_pid" || true
watch_pid=
run_leases "$RUN_DB" >/dev/null
if out=$(python3 "$CLIENT" keyd-usage --snapshot "$RESULTS/keyd_watch.json" --server-db "$RUN_DB" \
  --out "$RESULTS/keyd_usage.json" 2>"$RESULTS/keyd-usage.err"); then
  pass keyd-usage "$(jq -r '"\(.leases) lease key(s) of this run, usage $\(.usage_usd)"' <<<"$out")"
else
  stop keyd-usage "$(cat "$RESULTS/keyd-usage.err")"
fi
# serverd dies with this run's leases open, and only onion-up.sh is run again
# (by the onion service when testing the live services): it must come back, and
# the exact settlement below must still hold.
serverd_back() { # a new serverd answers on the onion base, and the units stayed up
  local pid
  pid=$(our_pid serverd) && [ "$pid" != "$serverd_pid" ] \
    && [ "$(serverd_base)" = "https://$H_KEYD" ] \
    && curl -fsS -m 5 -o /dev/null "http://127.0.0.1:$SERVERD_PORT/health" 2>/dev/null \
    && unit_active "${UNITS[0]}" && unit_active "${UNITS[1]}"
}
read -r open_leases _ < <(foreign_leases "$LOOPBACK_KEYD_BASE")
if [ "$open_leases" = 0 ]; then
  fail restart "no onion lease is open, so a restart would show nothing"
else
  serverd_pid=$(our_pid serverd)
  kill -KILL "$serverd_pid"
  e2e_log "killed serverd ($serverd_pid) with $open_leases onion lease(s) open"
  if [ -n "$against_running" ]; then
    t=$SECONDS
    if wait_for 420 serverd_back && wait_onions 300 "$SOCKS"; then
      pass restart "serverd killed with $open_leases lease(s) open; the services brought it back on the onion base in $((SECONDS - t))s"
    else
      stop restart "the services did not recover (journalctl --user -u ${UNITS[1]})"
    fi
  elif bash "$ROOT/scripts/onion-up.sh" > "$RESULTS/restart.log" 2>&1; then
    pass restart "serverd killed with $open_leases lease(s) open; onion-up.sh brought it back on the onion base"
  else
    tail -n 20 "$RESULTS/restart.log" >&2
    stop restart "onion-up.sh did not recover (run/e2e-tor/results/restart.log)"
  fi
fi
e2e_log "waiting for settlement (up to 600s)"
settled() {
  local total final
  read -r total final < <(run_leases "$RUN_DB")
  [ "${total:-0}" -gt 0 ] && [ "$total" = "$final" ]
}
out=
if wait_for 600 settled && out=$(python3 "$ROOT/tests/e2e/assert_settlement.py" \
  --server-db "$RUN_DB" --profile "$ZK_PROFILE" --wallet "http://127.0.0.1:$WALLET_PORT" \
  --keyd-usage "$RESULTS/keyd_usage.json" --b0 "$B0" --charge-cap "$REQUEST_CHARGE_CAP" \
  2>"$RESULTS/settlement.err"); then
  echo "$out" > "$RESULTS/settlement.json"
  pass settlement "$(jq -r '"\(.lease_count) lease(s) finalized, charge \(.charge_total_gwei) gwei = rounded keyd usage, <= cap"' <<<"$out")"
  pass balance-delta "$(jq -r '"B0 \(.b0_gwei) - B1 \(.b1_gwei) = \(.balance_delta_gwei) gwei = settled charge"' <<<"$out")"
else
  fail settlement "$(cat "$RESULTS/settlement.err" 2>/dev/null || echo "this run's leases are not finalized after 600s") ${out:0:600}"
  fail balance-delta "not verified (settlement failed)"
fi

# (12) The host's lunarproxy services kept their processes.
kill_own
if [ "$(host_services)" = "$HOST_BEFORE" ]; then
  pass host-untouched "same main pids: $HOST_BEFORE"
else
  fail host-untouched "before: $HOST_BEFORE; after: $(host_services)"
fi

echo
echo "first request: $FIRST_MS ms"
echo "follow-up requests: ${FOLLOW[0]}, ${FOLLOW[1]}, ${FOLLOW[2]} ms (median $(jq .follow_up_median_ms "$RESULTS/latency.json") ms)"
echo "(the third follow-up is a stream in a new conversation: its own proof, lease and Tor identity)"
