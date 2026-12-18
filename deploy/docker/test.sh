#!/usr/bin/env bash
# test.sh: tests of sidecar.sh, zkapi-run.sh and the inline commands and health
# checks of deploy/phala/compose.yml, without Docker and without Tor. Each
# service program is a stub that prints its arguments; `zkapi db init` also
# runs for real when run/bin/zkapi is there.
#   scripts/ob 'bash deploy/docker/test.sh'
# TEST_SH="busybox sh" runs the scripts in another shell than sh.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
read -r -a SH <<<"${TEST_SH:-sh}"
mkdir -p "$ROOT/run/tmp"
T=$(mktemp -d "$ROOT/run/tmp/docker-test.XXXXXX")
pids=()
cleanup() {
  [ "${#pids[@]}" = 0 ] || kill "${pids[@]}" 2>/dev/null || true
  rm -rf "$T"
}
trap cleanup EXIT
die() { echo "FAIL: $*" >&2; exit 1; }
ok() { echo "ok   $*"; }

mkdir "$T/bin" "$T/data"
cat > "$T/bin/tor" <<'STUB'
#!/bin/sh
# Makes the onion keys that the configuration asks for, as tor does.
for dir in $(sed -n 's/^HiddenServiceDir //p' "$4"); do
  echo "key of $dir" > "$dir/hs_ed25519_public_key"
  printf '%s.onion\n' "$(printf '%056d' 0 | tr 0 a)" > "$dir/hostname"
done
exec sleep 30
STUB
for name in zkapi zkapi-indexerd zkapi-challenged node; do
  cat > "$T/bin/$name" <<'STUB'
#!/bin/sh
[ -z "${STUB_OUT:-}" ] || echo "$STUB_OUT" >&2
[ -z "${ZKAPI_CHALLENGE_VAULT:-}" ] || echo "signer chain=$ZKAPI_CHALLENGE_CHAIN_ID vault=$ZKAPI_CHALLENGE_VAULT"
printf 'arg %s\n' "$@"
exit "${STUB_STATUS:-0}"
STUB
done
printf '#!/bin/sh\nprintf "arg %%s\\n" "$@"\n' > "$T/bin/python3"
chmod +x "$T/bin/"*

APP_ID=0123456789abcdef0123456789abcdef01234567
VAULT=0x00000000000000000000000000000000000000aA
MANIFEST=$(jq -nc --arg vault "$VAULT" '{deployment_status: "deployed", deployment_id: "t", chain_id: 11155111,
  contract_address: $vault, deploy_block: 7, request_charge_cap: 6, native_price_feed_address: $vault,
  native_price_feed_decimals: 8, native_price_max_age_seconds: 3600,
  privacy_mode: {ephemeral_key_source: "direct"}}')
trusted() { jq -c '{trusted_deployment: {chain_id, deployment_id, deploy_block, contract_address}}' <<<"$1"; }

# init APP_ID GATEWAY [MANIFEST] [ENDPOINTS]: a first boot on fresh volumes.
init() {
  local manifest=${3:-$MANIFEST}
  rm -rf "$T/v"
  mkdir -p "$T"/v/{config,pki,tls,onion,tmp}
  env PATH="$T/bin:$PATH" LUNAR_CONFIG_DIR="$T/v/config" LUNAR_PKI_DIR="$T/v/pki" LUNAR_TLS_DIR="$T/v/tls" \
    LUNAR_ONION_DIR="$T/v/onion" LUNAR_TMP_DIR="$T/v/tmp" LUNAR_ROOTS=/dev/null \
    DSTACK_APP_ID="$1" DSTACK_GATEWAY_DOMAIN="$2" LUNAR_ENDPOINTS="${4:-tls}" KEYD_CONFIG='{}' \
    LUNAR_MANIFEST_B64="$(printf '%s' "$manifest" | base64 | tr -d '\n')" \
    LUNAR_TRUSTED_B64="$(trusted "$manifest" | base64 | tr -d '\n')" \
    "${SH[@]}" "$ROOT/deploy/docker/sidecar.sh" init > "$T/out" 2>&1
}
refused() {
  local what=$1
  shift
  if init "$@"; then die "init accepted $what"; fi
  [ ! -e "$T/v/config/stack.env" ] || die "init wrote stack.env for $what"
  grep -q '^\[sidecar\] error: ' "$T/out" || { cat "$T/out" >&2; die "no reason for $what"; }
  ok "init refuses $what"
}

nl=$'\n'
init "$APP_ID" gw.example "$MANIFEST" onion || { cat "$T/out" >&2; die "init, onion endpoints"; }
grep -Eqx 'KEYD_HOST=a{56}\.onion' "$T/v/config/stack.env" || die "onion KEYD_HOST"
init "$APP_ID" gw-1.example.network || { cat "$T/out" >&2; die "init, tls endpoints"; }
diff - "$T/v/config/stack.env" <<EOT || die "stack.env"
CHAIN_ID=11155111
VAULT=$VAULT
DEPLOY_BLOCK=7
PRICE_FEED=$VAULT
PRICE_FEED_DECIMALS=8
PRICE_MAX_AGE=3600
REQUEST_CHARGE_CAP=6
KEYD_HOST=$APP_ID-18714s.gw-1.example.network
KEYD_BASE=https://$APP_ID-18714s.gw-1.example.network
EOT
ok "init writes stack.env"
cp -R "$T/v/config" "$T/good"

# The review's reproduction: grep took the first line and the rest became shell.
# shellcheck disable=SC2016
refused "a second line in the gateway domain" "$APP_ID" "gw.example${nl}"'nsComment=`echo INJECTED seed=\$ZKAPI_STATE_SEED 1>&2`'
refused "a trailing newline in the gateway domain" "$APP_ID" "gw.example$nl"
# shellcheck disable=SC2016
for bad in 'gw.example;id' '$(id)' 'gw example' .gw gw- GW.example 'gw/x'; do
  refused "the gateway domain '$bad'" "$APP_ID" "$bad"
done
refused "a second line in the app id" "$APP_ID${nl}x" gw.example
refused "a short app id" "${APP_ID%?}" gw.example
for key in contract_address native_price_feed_address; do
  # shellcheck disable=SC2016
  refused "a second line in $key" "$APP_ID" gw.example "$(jq -c --arg k "$key" '.[$k] += "\nX=`id`"' <<<"$MANIFEST")"
done
refused "a chain id that is no integer" "$APP_ID" gw.example "$(jq -c '.chain_id = "1;id"' <<<"$MANIFEST")"

# Even a hostile stack.env is only data to its readers.
cp -R "$T/good" "$T/evil"
# shellcheck disable=SC2016
{
  sed -e '/^KEYD_/d' -e '/^CHAIN_ID=/d' "$T/good/stack.env"
  echo 'CHAIN_ID=`echo PWNED$ZKAPI_STATE_SEED >&2`'
  echo 'KEYD_HOST=$(echo PWNED >&2)'
  echo 'KEYD_BASE=$(echo PWNED >&2)'
  echo 'PATH=/nonexistent'
  echo 'echo PWNED >&2'
} > "$T/evil/stack.env"
run() { # run CONFIG COMMAND...: a service command, its output in $T/out
  local config=$1
  shift
  env PATH="$T/bin:$PATH" LUNAR_CONFIG_DIR="$T/$config" LUNAR_DATA_DIR="$T/data" ZKAPI_PROOF_SETUP_DIR=/setup \
    LEASE_TTL=300 SETTLEMENT_GRACE=5 SETTLEMENT_DEADLINE=14400 ZKAPI_RPC_URL=https://rpc.example/key \
    ZKAPI_STATE_SEED=5eed ZKAPI_CLEAR_SEED=5eed ZKAPI_OPENROUTER_MANAGEMENT_KEY=key \
    ZKAPI_CHALLENGE_SENDER=0x1 ZKAPI_CHALLENGE_MAX_FEE_PER_GAS_WEI=3 \
    ZKAPI_CHALLENGE_MAX_PRIORITY_FEE_PER_GAS_WEI=2 ZKAPI_CHALLENGE_PRIORITY_FEE_PER_GAS_WEI=1 \
    "$@" > "$T/out" 2>&1
}
inert() { ! grep -Eq '^PWNED' "$T/out" || { cat "$T/out" >&2; die "$1 ran code from stack.env"; }; }
for service in server challenger indexer; do
  run good "${SH[@]}" "$ROOT/deploy/docker/zkapi-run.sh" "$service" || { cat "$T/out" >&2; die "zkapi-run $service"; }
  for arg in 11155111 "$VAULT"; do grep -qx "arg $arg" "$T/out" || die "zkapi-run $service: no argument $arg"; done
  run evil "${SH[@]}" "$ROOT/deploy/docker/zkapi-run.sh" "$service" || die "zkapi-run $service, hostile stack.env"
  inert "zkapi-run $service"
  # shellcheck disable=SC2016
  grep -qxF 'arg `echo PWNED$ZKAPI_STATE_SEED >&2`' "$T/out" || die "zkapi-run $service changed the value"
done
ok "zkapi-run parses stack.env"
run good "${SH[@]}" "$ROOT/deploy/docker/sidecar.sh" shim || die "shim"
grep -qx "arg $APP_ID-18714s.gw-1.example.network" "$T/out" || die "shim arguments"
run evil "${SH[@]}" "$ROOT/deploy/docker/sidecar.sh" shim || die "shim, hostile stack.env"
inert shim
ok "shim parses stack.env"

# The inline commands, as docker compose passes them: $$ is $.
python3 -c 'import yaml' || die "needs python3 with PyYAML"
inline() { # inline PYTHON: an expression over the services s
  python3 -c '
import sys, yaml
s = yaml.safe_load(open(sys.argv[1]))["services"]
sys.stdout.write(eval(sys.argv[2]).replace("$$", "$"))' "$ROOT/deploy/phala/compose.yml" "$1"
}
! grep -nE '(^|[ ;])\. /config/' "$ROOT/deploy/phala/compose.yml" || die "a service sources a file of /config"
inline 's["signer"]["command"][0]' > "$T/signer.sh"
for config in good evil; do
  sed "s#/config/#$T/$config/#g" "$T/signer.sh" > "$T/signer-$config.sh"
  run "$config" "${SH[@]}" -ec "$(cat "$T/signer-$config.sh")" || { cat "$T/out" >&2; die "signer command"; }
  inert signer
  [ "$config" = evil ] || grep -qx "signer chain=11155111 vault=$VAULT" "$T/out" || die "signer environment"
done
ok "signer parses stack.env"

inline 's["rpc"]["command"][0]' | sed '/cat > /,$d' > "$T/rpc.sh"
grep -q PUBLIC_RPC_URL "$T/rpc.sh" || die "no check of PUBLIC_RPC_URL"
rpc() { PUBLIC_RPC_URL=$1 "${SH[@]}" -ec "$(cat "$T/rpc.sh")" > "$T/out" 2>&1; }
for good in https://ethereum-sepolia-rpc.publicnode.com 'https://u@h.example:8443/v3/k_e~y?a=b&c=%20'; do
  rpc "$good" || die "rpc refuses $good"
done
# shellcheck disable=SC1003,SC2016
for bad in '' https:// http://h.example 'https://h";} location /x { #' 'https://h/$upstream' "https://h${nl}x" "x${nl}https://h" 'https://h\'; do
  if rpc "$bad"; then die "rpc accepts '$bad'"; fi
done
ok "rpc checks PUBLIC_RPC_URL"

# db-init.
db_init() { run good env "$@" "${SH[@]}" "$ROOT/deploy/docker/zkapi-run.sh" db-init; }
db_init || die "db-init"
locked='Error: database error: cannot acquire exclusive server database writer lock; another server may be running: Resource temporarily unavailable'
db_init STUB_STATUS=1 STUB_OUT="$locked" || die "db-init fails on the lock of a running server"
if db_init STUB_STATUS=1 STUB_OUT='Error: refusing to initialize'; then die "db-init hides a refusal"; fi
ok "db-init accepts a held lock and nothing else"
if [ -x "$ROOT/run/bin/zkapi" ] && [ -f "$ROOT/run/deploy/trusted.json" ] && command -v flock >/dev/null; then
  # The real binary, on a database of its own.
  mkdir "$T/real"
  ln -sf "$ROOT/run/bin/zkapi" "$T/bin/zkapi"
  cp "$ROOT/run/deploy/trusted.json" "$T/real/"
  cp "$T/good/stack.env" "$T/real/"
  real() {
    run real ZKAPI_PROOF_SETUP_DIR="$ROOT/third_party/zkapi/protocol/setup/v2-concession-dev" \
      "${SH[@]}" "$ROOT/deploy/docker/zkapi-run.sh" db-init
  }
  real || { cat "$T/out" >&2; die "db init"; }
  grep -q '"bound"' "$T/out" || { cat "$T/out" >&2; die "db init did not bind"; }
  real || { cat "$T/out" >&2; die "second db init"; }
  grep -q already_bound "$T/out" || { cat "$T/out" >&2; die "the second db init did not find the binding"; }
  exec 9<> "$T/data/server.db.server-writer.lock"
  flock -n 9 || die "test lock"
  real || { cat "$T/out" >&2; die "db init while serverd holds the lock"; }
  grep -q 'in use by a running server' "$T/out" || die "db init took a held lock"
  jq '.trusted_deployment.contract_address = "0x00000000000000000000000000000000000000bb"' \
    "$ROOT/run/deploy/trusted.json" > "$T/real/trusted.json"
  if real; then die "db init accepts another vault's database while locked"; fi
  grep -q 'refusing to initialize' "$T/out" || { cat "$T/out" >&2; die "another vault: wrong reason"; }
  exec 9>&-
  ok "db-init with the real zkapi: bound, already bound, locked, another vault"
else
  echo "skip db-init with the real zkapi (needs run/bin/zkapi, run/deploy/trusted.json and flock)"
fi

# The health checks that stand in for logs, against fake status servers.
NODE=$(command -v node || true)
if [ -n "$NODE" ]; then
  cat > "$T/fake.mjs" <<'JS'
import { createServer } from 'node:http';
import { readFileSync, writeFileSync } from 'node:fs';
const [dir] = process.argv.slice(2);
createServer((request, response) => {
  const { code, body } = JSON.parse(readFileSync(`${dir}/reply`, 'utf8'));
  response.statusCode = code;
  response.end(JSON.stringify(body));
}).listen(0, '127.0.0.1', function () { writeFileSync(`${dir}/port`, String(this.address().port)); });
JS
  echo '{"code":200,"body":{}}' > "$T/reply"
  "$NODE" "$T/fake.mjs" "$T" & pids+=($!)
  for _ in $(seq 50); do [ -s "$T/port" ] && break; sleep 0.1; done
  port=$(cat "$T/port")
  inline 's["challenger"]["healthcheck"]["test"][1]' | sed "s/:18725/:$port/" > "$T/challenger-health"
  inline 's["signer"]["healthcheck"]["test"][4]' | sed "s/:18724/:$port/" > "$T/signer-health"
  challenger() { "${SH[@]}" -c "$(cat "$T/challenger-health")" >/dev/null 2>&1; }
  signer() { "$NODE" --input-type=module -e "$(cat "$T/signer-health")" >/dev/null 2>&1; }
  expect() { # expect healthy|unhealthy CHECK REPLY
    echo "$3" > "$T/reply"
    if "$2"; then got=healthy; else got=unhealthy; fi
    [ "$got" = "$1" ] || die "$2 is $got on $3"
  }
  expect healthy challenger '{"code":200,"body":{"status":"ok","poll_age_seconds":3,"alarms":[]}}'
  expect unhealthy challenger '{"code":200,"body":{"status":"warning","poll_age_seconds":null,"alarms":[]}}'
  expect unhealthy challenger '{"code":503,"body":{"status":"critical","poll_age_seconds":3,"alarms":[]}}'
  expect healthy signer '{"code":200,"body":{"jsonrpc":"2.0","id":1,"result":{"warnings":[]}}}'
  expect unhealthy signer '{"code":200,"body":{"jsonrpc":"2.0","id":1,"result":{"warnings":["balance_below_required"]}}}'
  expect unhealthy signer '{"code":200,"body":{"jsonrpc":"2.0","id":1,"error":{"code":-32603}}}'
  ok "challenger and signer health checks"
else
  echo "skip the health checks (needs node)"
fi
echo "all passed"
