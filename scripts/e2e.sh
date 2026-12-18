#!/usr/bin/env bash
# e2e.sh: THE gate. From a fresh chain on orbital-one: build-zkapi.sh (warm:
# run/bin always matches the synced fork), chain-up --fresh, stack-up, then a
# user side under run/e2e/: stock lunarproxy (upstream main,
# unmodified) with our zkapi-clientd build and ZKAPI_DEPLOYMENT_MANIFEST
# (through lunarproxy --env-file), zkapi mode, transport direct. The user
# funds and deposits from an anvil account, chats, streams, probes the lease
# cap; the script then checks keyd's usage, serverd's settlement and the
# exact private-balance delta, runs a withdrawal drill, and checks that the
# host's own lunarproxy services were not touched and that no file under run/
# (except lunarproxy's own transcript) holds the prompt's canary.
# Prints a check | result | detail table; exits non-zero on any FAIL.
# Ports: 18730 (lunarproxy), 18731 (clientd), 18732 (walletd). The operator
# stack is left running; the e2e processes are stopped. See tests/e2e/README.md.
# Runs on orbital-one only: scripts/ob 'bash scripts/e2e.sh'.
set -euo pipefail
umask 077

ROOT=$(cd "$(dirname "$0")/.." && pwd)
# shellcheck source=lib/e2e-common.sh
source "$ROOT/scripts/lib/e2e-common.sh"

case "${1:-}" in
  '') ;;
  -h|--help) sed -n '2,15p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
  *) echo "usage: e2e.sh" >&2; exit 2 ;;
esac
if [ "$(uname -s)" != Linux ]; then
  echo "e2e.sh runs on orbital-one only (scripts/ob 'bash scripts/e2e.sh')" >&2
  exit 1
fi
for t in go git curl jq cast python3 setsid timeout grep; do
  command -v "$t" >/dev/null 2>&1 || { echo "[e2e] missing on PATH: $t" >&2; exit 1; }
done

CLIENT=$ROOT/scripts/lib/e2e_client.py
T0=$SECONDS

finish() {
  local rc=$?
  trap - EXIT
  set +e
  [ -d "$RESULTS" ] && touch "$RESULTS/keyd_watch.stop"
  kill_own
  rm -f "$E2E"/.hdr.* "$E2E/canary-control"
  if [ "$rc" != 0 ] && ! e2e_failed; then
    fail aborted "e2e.sh stopped early (exit $rc) at ${E2E_ERR:-an unknown command}"
  fi
  e2e_summary
  echo "[e2e] $((SECONDS - T0))s; transcript: run/e2e/transcript.log; stack left running"
  if e2e_failed; then exit 1; fi
  exit 0
}
trap finish EXIT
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

# (0) Leftovers of an earlier run (ours only).
mkdir -p "$E2E"
kill_own

# (1) Operator side from scratch, on binaries built from the synced fork (a
# warm build takes seconds; stack-up itself only checks that they exist).
e2e_log "build-zkapi (log: run/logs/e2e-build.log)"
mkdir -p "$LOGS"
if ! bash "$ROOT/scripts/build-zkapi.sh" > "$LOGS/e2e-build.log" 2>&1; then
  tail -n 30 "$LOGS/e2e-build.log" >&2
  stop binaries "build-zkapi.sh failed"
fi
pass binaries "run/bin built from the synced fork; clientd sha256 $(sha256sum "$RUN/bin/zkapi-clientd" | cut -c1-12), walletd $(sha256sum "$RUN/bin/zkapi-walletd" | cut -c1-12)"
e2e_log "chain-up --fresh"
bash "$ROOT/scripts/chain-up.sh" --fresh || stop stack "chain-up --fresh failed"
e2e_log "stack-up"
bash "$ROOT/scripts/stack-up.sh" || stop stack "stack-up failed"
pass stack "fresh chain $(jq -r .deployment_id "$RUN/deploy/lunar.json"), vault $(jq -r .contract_address "$RUN/deploy/lunar.json" | cut -c1-10)"

# (2) A clean user side; only the lunarproxy clone is kept.
find "$E2E" -mindepth 1 -maxdepth 1 ! -name lunarproxy -exec rm -rf {} +
mkdir -p "$E2E/bin" "$LP_HOME/run" "$(dirname "$LP_CONFIG")" "$RESULTS"

# (3a) Stock lunarproxy from upstream main, unmodified.
if [ ! -d "$LP_SRC/.git" ]; then
  rm -rf "$LP_SRC"
  git clone -q "$LP_REPO" "$LP_SRC" || stop lunarproxy-upstream "git clone $LP_REPO failed"
else
  git -C "$LP_SRC" fetch -q origin main || stop lunarproxy-upstream "git fetch failed"
  git -C "$LP_SRC" reset -q --hard origin/main
  git -C "$LP_SRC" clean -qffdx
fi
upstream=$(git ls-remote "$LP_REPO" refs/heads/main | cut -f1)
head=$(git -C "$LP_SRC" rev-parse HEAD)
dirty=$(git -C "$LP_SRC" status --porcelain)
[ -n "$upstream" ] && [ "$head" = "$upstream" ] || stop lunarproxy-upstream "HEAD $head != upstream main $upstream"
[ -z "$dirty" ] || stop lunarproxy-upstream "the clone is modified: $dirty"
(cd "$LP_SRC" && go build -o "$LP_BIN" .) || stop lunarproxy-upstream "go build failed"
[ -z "$(git -C "$LP_SRC" status --porcelain)" ] || stop lunarproxy-upstream "the build modified the clone"
pass lunarproxy-upstream "main @ ${head:0:12}, clean, built"

# (3b) The zkapi profile, made by our clientd against run/deploy/lunar.json.
# source: ZKAPI_PROOF_SETUP_DIR (not exported).
# shellcheck source=/dev/null
source "$RUN/zkapi.env"
{
  printf 'ZKAPI_DEPLOYMENT_MANIFEST=%s\n' "$RUN/deploy/lunar.json"
  printf 'SSL_CERT_FILE=%s\n' "$RUN/ca/ca.crt"
} > "$CLIENT_ENV"
# config --setup saves the profile first, then starts the service and waits
# for funds; it is stopped as soon as the profile exists (serve, started by
# lunarproxy, resumes the funding flow).
(
  set -a
  # shellcheck source=/dev/null
  . "$CLIENT_ENV"
  set +a
  export HOME=$LP_HOME
  exec setsid "$RUN/bin/zkapi-clientd" --config-dir "$ZK_PROFILE" config --setup --network mainnet \
    --relay-url= --listen "127.0.0.1:$ZK_PORT" --zkapi-binary "$RUN/bin/zkapi-walletd" \
    --proof-setup-dir "$ZKAPI_PROOF_SETUP_DIR" --web-search=false
) > "$E2E/setup.log" 2>&1 < /dev/null &
setup_pid=$!
wait_for 60 jq -e '.listen and .zkapi.bridge_token' "$ZK_PROFILE/config.json" >/dev/null 2>&1 || true
kill -INT "$setup_pid" 2>/dev/null || true
for _ in $(seq 100); do kill -0 "$setup_pid" 2>/dev/null || break; sleep 0.1; done
kill -KILL "$setup_pid" 2>/dev/null || true
wait "$setup_pid" 2>/dev/null || true
kill_own
[ -s "$ZK_PROFILE/config.json" ] || { tail -n 20 "$E2E/setup.log" >&2; stop profile "zkapi-clientd config --setup made no profile"; }
# The wallet companion's default port (127.0.0.1:8790) is the stock
# lunarproxy default listen, held on orbital-one by the lunarproxy-direct
# service; this profile's companion gets its own port. No CLI flag sets it.
jq --arg u "http://127.0.0.1:$WALLET_PORT" '.zkapi.client_url = $u' "$ZK_PROFILE/config.json" > "$ZK_PROFILE/config.json.tmp"
mv "$ZK_PROFILE/config.json.tmp" "$ZK_PROFILE/config.json"
[ "$(jq -r .zkapi.network "$ZK_PROFILE/config.json")" = mainnet ] \
  && [ "$(jq -r .listen "$ZK_PROFILE/config.json")" = "127.0.0.1:$ZK_PORT" ] \
  || stop profile "the profile does not have the requested settings"
pass profile "network mainnet via the manifest, clientd 127.0.0.1:$ZK_PORT, walletd 127.0.0.1:$WALLET_PORT"

# (3c) lunarproxy: zkapi mode, transport direct, our clientd, the env file.
lp() {
  env HOME="$LP_HOME" XDG_RUNTIME_DIR="$LP_HOME/run" LUNARPROXY_CONFIG="$LP_CONFIG" "$LP_BIN" "$@"
}
lp config --transport direct --zkapi-mode mainnet --zkapi-bin "$RUN/bin/zkapi-clientd" \
  --zkapi-config-dir "$ZK_PROFILE" --zkapi-port "$ZK_PORT" --listen "$LP_LISTEN" \
  --env-file "$CLIENT_ENV" > "$E2E/lpconfig.log" 2>&1 || { cat "$E2E/lpconfig.log" >&2; stop lunarproxy "lunarproxy config failed"; }
lp_bg() {
  (
    export HOME=$LP_HOME XDG_RUNTIME_DIR=$LP_HOME/run LUNARPROXY_CONFIG=$LP_CONFIG
    exec setsid "$LP_BIN" "$@"
  ) >> "$TRANSCRIPT" 2>&1 < /dev/null &
}

# (3d) Funding, as a user does it: lunarproxy deposit zkapi prints the deposit
# banner, waits for the funds, and stops once the note is open.
lp_bg deposit zkapi
deposit_pid=$!
e2e_log "lunarproxy deposit zkapi (pid $deposit_pid); waiting for its deposit banner"
banner_address() { sed -n 's/^  address: \(0x[0-9a-fA-F]\{40\}\)$/\1/p' "$TRANSCRIPT" | tail -1; }
has_banner() { [ -n "$(banner_address)" ] || ! kill -0 "$deposit_pid" 2>/dev/null; }
wait_for 180 has_banner || true
FUND_ADDR=$(banner_address)
if [ -z "$FUND_ADDR" ]; then
  tail -n 20 "$TRANSCRIPT" >&2
  stop funding "no deposit address from lunarproxy deposit within 180s"
fi
cast send --rpc-url "$RPC" --mnemonic "$ANVIL_MNEMONIC" --mnemonic-index 1 "$FUND_ADDR" \
  --value 1ether > "$E2E/fund.log" 2>&1 || { cat "$E2E/fund.log" >&2; stop funding "cast send failed"; }
e2e_log "sent 1 ETH to $FUND_ADDR; waiting for the deposit"
deposit_done() { ! kill -0 "$deposit_pid" 2>/dev/null; }
wait_for 300 deposit_done || true
deposit_rc=0
if kill -0 "$deposit_pid" 2>/dev/null; then
  deposit_rc=timeout
else
  wait "$deposit_pid" || deposit_rc=$?
fi
if [ "$deposit_rc" != 0 ] || ! grep -q '^== zkAPI deposit complete' "$TRANSCRIPT"; then
  tail -n 20 "$TRANSCRIPT" >&2
  stop funding "lunarproxy deposit zkapi did not complete within 300s (rc $deposit_rc)"
fi
kill_own

# (3e) lunarproxy start: serve on the funded profile.
lp_bg start
echo $! > "$LP_PIDFILE"
e2e_log "lunarproxy start (pid $(cat "$LP_PIDFILE"))"
lp_alive() { kill -0 "$(cat "$LP_PIDFILE")" 2>/dev/null; }
# A funded profile reports a bare "zkapi: daemon ready" (the balance only
# when serve printed it before its port opened).
ready_line() { grep -o '^zkapi: daemon ready.*' "$TRANSCRIPT" 2>/dev/null | tail -1; }
is_ready() { { [ -n "$(ready_line)" ] && curl -fsS -m 3 -o /dev/null "http://$LP_LISTEN/healthz"; } || ! lp_alive; }
wait_for 300 is_ready || true
if ! lp_alive || ! curl -fsS -m 3 -o /dev/null "http://$LP_LISTEN/healthz"; then
  tail -n 20 "$TRANSCRIPT" >&2
  stop funding "lunarproxy start not ready within 300s"
fi
[ -n "$(ready_line)" ] || stop funding "lunarproxy serves, but printed no 'zkapi: daemon ready'"
B0=$(private_balance_gwei) || stop funding "the wallet reports no private balance"
[ "$B0" -gt 0 ] || stop funding "the private balance is 0 after the deposit"
ready_eth=$(ready_line | sed -n 's/.*private balance \([0-9.]*\) ETH.*/\1/p')
if [ -n "$ready_eth" ]; then
  ready_gwei=$(python3 -c 'import decimal,sys; print(int(decimal.Decimal(sys.argv[1]) * 10**9))' "$ready_eth")
  [ "$ready_gwei" = "$B0" ] || stop funding "lunarproxy reports $ready_eth ETH, the wallet $B0 gwei"
fi
pass funding "1 ETH from anvil #1, deposited; B0 = $B0 gwei"

# (4) Requests through lunarproxy, all inside one key-reuse window. Every
# prompt (reply, stream, refused) carries the canary.
CANARY="e2e-$(python3 -c 'import uuid; print(uuid.uuid4())')"
export E2E_CANARY=$CANARY
# check_client NAME JQ-DETAIL SUBCOMMAND ARGS...
check_client() {
  local name=$1 detail=$2 out
  shift 2
  if out=$(python3 "$CLIENT" "$@" 2>"$RESULTS/$name.err"); then
    echo "$out" > "$RESULTS/$name.json"
    pass "$name" "$(jq -r "$detail" <<<"$out")"
  else
    echo "$out" > "$RESULTS/$name.json"
    fail "$name" "$(cat "$RESULTS/$name.err") $(jq -c 'del(.ok)' <<<"$out" 2>/dev/null)"
  fi
}
URL=http://$LP_LISTEN
# keyd's view of the lease keys, polled until after the last request
# (settlement deletes a key once its lease is settled).
python3 "$CLIENT" keyd-watch --keyd "http://127.0.0.1:$KEYD_PORT" --keyd-env "$RUN/secrets/keyd.env" \
  --server-db "$RUN/zkapi/server.db" --out "$RESULTS/keyd_watch.json" --stop-file "$RESULTS/keyd_watch.stop" &
watch_pid=$!
check_client reply '"HTTP \(.status), model \(.model), \(.content_chars) chars, \(.usage.total_tokens // "?") tokens"' chat --url "$URL" --model "$MODEL"
check_client stream '"HTTP \(.status), \(.chunks) chunks, \(.content_deltas) content deltas, [DONE]"' stream --url "$URL" --model "$MODEL"
check_client cap-refusal '"HTTP \(.status) JSON error, no completion; keyd: spending limit on lease key \(.keyd_key)"' capprobe \
  --url "$URL" --model "$MODEL" --keyd-log "$LOGS/keyd.log" --server-db "$RUN/zkapi/server.db"
# A refusal must not wedge the wallet: the next chat is served and paid.
check_client reply-after-refusal '"HTTP \(.status), model \(.model), \(.content_chars) chars"' chat --url "$URL" --model "$MODEL"
# Let the last request's usage reach keyd's poller, then stop it.
sleep 2
touch "$RESULTS/keyd_watch.stop"
wait "$watch_pid" || true
check_client keyd-usage '"\(.leases) lease key(s) \(.hashes | join(",")), usage $\(.usage_usd)"' keyd-usage \
  --snapshot "$RESULTS/keyd_watch.json" --server-db "$RUN/zkapi/server.db" --out "$RESULTS/keyd_usage.json"

# (5) Settlement and the exact balance delta.
e2e_log "waiting for settlement (up to 480s)"
if [ -s "$RESULTS/keyd_usage.json" ] && out=$(python3 "$ROOT/tests/e2e/assert_settlement.py" \
  --server-db "$RUN/zkapi/server.db" --profile "$ZK_PROFILE" --wallet "http://127.0.0.1:$WALLET_PORT" \
  --keyd-usage "$RESULTS/keyd_usage.json" --b0 "$B0" --charge-cap "$REQUEST_CHARGE_CAP" \
  2>"$RESULTS/settlement.err"); then
  echo "$out" > "$RESULTS/settlement.json"
  pass settlement "$(jq -r '"\(.lease_count) lease(s) finalized, charge \(.charge_total_gwei) gwei = rounded keyd usage, <= cap"' <<<"$out")"
  pass balance-delta "$(jq -r '"B0 \(.b0_gwei) - B1 \(.b1_gwei) = \(.balance_delta_gwei) gwei = settled charge"' <<<"$out")"
else
  echo "${out:-}" > "$RESULTS/settlement.json"
  fail settlement "$(cat "$RESULTS/settlement.err" 2>/dev/null) $(jq -c 'del(.ok)' <<<"${out:-}" 2>/dev/null)"
  fail balance-delta "not verified (settlement failed)"
fi

# (6) Withdrawal drill: explicit-options private withdrawal of the whole
# balance to a fresh address, the network fee paid by the local wallet.
withdraw() {
  (
    set -a
    # shellcheck source=/dev/null
    . "$CLIENT_ENV"
    set +a
    export HOME=$LP_HOME
    timeout 300 "$RUN/bin/zkapi-clientd" --config-dir "$ZK_PROFILE" withdraw "$@" < /dev/null
  )
}
drill() {
  local help dest before after id b1 _
  help=$("$RUN/bin/zkapi-clientd" withdraw --help 2>&1 || true)
  if [[ "$help" != *-approve* ]]; then
    skip withdraw-drill "zkapi-clientd withdraw has no explicit --to/--approve path"
    return 0
  fi
  # The CLI supports the drill: from here on any failure fails the gate.
  dest=$(cast wallet new --json | jq -r '.[0].address')
  before=$(cast balance --rpc-url "$RPC" "$dest")
  # Fees come from the local signing address (the funding address).
  cast send --rpc-url "$RPC" --mnemonic "$ANVIL_MNEMONIC" --mnemonic-index 1 "$FUND_ADDR" \
    --value 0.05ether >> "$E2E/fund.log" 2>&1 || { fail withdraw-drill "could not fund the signing address"; return 0; }
  if ! withdraw --to "$dest" --fees wallet > "$E2E/withdraw-quote.log" 2>&1; then
    fail withdraw-drill "no quote: $(grep -v '^$' "$E2E/withdraw-quote.log" | tail -1)"
    return 0
  fi
  id=$(sed -n 's/.*--approve \([^ ]*\)$/\1/p' "$E2E/withdraw-quote.log" | tail -1)
  if [ -z "$id" ]; then
    fail withdraw-drill "the quote offered no approval: $(grep -v '^$' "$E2E/withdraw-quote.log" | tail -1)"
    return 0
  fi
  if ! withdraw --approve "$id" > "$E2E/withdraw.log" 2>&1; then
    fail withdraw-drill "approve failed: $(grep -v '^$' "$E2E/withdraw.log" | tail -1)"
    return 0
  fi
  for _ in $(seq 60); do
    after=$(cast balance --rpc-url "$RPC" "$dest")
    [ "$after" != "$before" ] && break
    cast rpc --rpc-url "$RPC" anvil_mine 1 >/dev/null 2>&1 || true
    withdraw --resume >> "$E2E/withdraw.log" 2>&1 || true
    sleep 5
  done
  if [ "$after" = "$before" ]; then
    fail withdraw-drill "approved, but $dest received nothing in 300s: $(grep -v '^$' "$E2E/withdraw.log" | tail -1)"
    return 0
  fi
  b1=$(jq -r '.b1_gwei // empty' "$RESULTS/settlement.json" 2>/dev/null || true)
  if [ -n "$b1" ] && [ "$after" != "${b1}000000000" ]; then
    fail withdraw-drill "${dest:0:10}… received $after wei, not the private balance $b1 gwei"
    return 0
  fi
  pass withdraw-drill "the whole private balance ($(cast from-wei "$after") ETH) reached fresh ${dest:0:10}…"
}
drill

# (7) The host's lunarproxy services kept their processes.
if [ "$(host_services)" = "$HOST_BEFORE" ]; then
  pass host-untouched "same main pids: $HOST_BEFORE"
else
  fail host-untouched "before: $HOST_BEFORE; after: $(host_services)"
fi

# (8) No prompt logging: the canary is in no file under run/ but lunarproxy's
# own transcript. A control file first proves the scan finds it.
# A file that cannot be read was not checked: any scan error other than a file
# that vanished meanwhile (a temporary of the live stack) is kept in scan_errs.
SCAN_ERR=$RESULTS/scan.err
scan() {
  LC_ALL=C find "$RUN" -path "$LP_SRC" -prune -o -type f -print0 2>> "$SCAN_ERR" \
    | LC_ALL=C xargs -0 -r grep -laF -e "$CANARY" -- 2>> "$SCAN_ERR" | grep -vxF "$TRANSCRIPT" || true
}
: > "$SCAN_ERR"
printf 'control %s\n' "$CANARY" > "$E2E/canary-control"
control=$(scan)
rm -f "$E2E/canary-control"
kill_own
hits=$(scan)
scan_errs=$(grep -v ': No such file or directory$' "$SCAN_ERR" || true)
if [ "${#CANARY}" -lt 40 ] || [ "$control" != "$E2E/canary-control" ]; then
  fail no-prompt-logging "the scan does not find a planted canary; it proves nothing"
elif [ -n "$hits" ]; then
  fail no-prompt-logging "canary found in: $(tr '\n' ' ' <<<"$hits")"
elif [ -n "$scan_errs" ]; then
  fail no-prompt-logging "not every file was scanned: $(head -n 3 <<<"$scan_errs" | tr '\n' ' ')"
else
  pass no-prompt-logging "canary ${CANARY:0:12}… (in the reply, stream and refused prompts) in no file under run/ (transcript excluded; $(grep -c -F -e "$CANARY" "$TRANSCRIPT" || true) transcript hits)"
fi
