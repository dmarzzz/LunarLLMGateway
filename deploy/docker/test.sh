#!/usr/bin/env bash
# test.sh: tests of sidecar.sh, zkapi-run.sh, verify-images.sh, clientd.sh,
# check-public.sh and the inline commands and health checks of
# deploy/phala/compose.yml, in its Phala renders and in the plain one
# (docs/PLAIN.md), and of the log settings in docs/PHALA.md's commands, without
# Docker and without Tor. Each service program is a stub that prints its
# arguments; `zkapi db init` and zkapi-challenged also run for real when run/bin
# has them.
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
chmod +x "$T/bin/"*

APP_ID=0123456789abcdef0123456789abcdef01234567
VAULT=0x00000000000000000000000000000000000000aA
SENDER_A=0x00000000000000000000000000000000000000a1
SENDER_B=0x00000000000000000000000000000000000000b2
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
    LUNAR_ONION_DIR="$T/v/onion" LUNAR_TMP_DIR="$T/v/tmp" \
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

# The Go toolchain takes every *.go file for source, so no Dockerfile may end so.
[ -z "$(find "$ROOT/deploy/docker" "$ROOT/deploy/phala" -name '*.go')" ] || die "a file that Go would compile"
if grep -rnE 'Dockerfile\.go\b' "$ROOT/deploy" "$ROOT/.github" --exclude=test.sh; then die "a reference to the old Dockerfile name"; fi

nl=$'\n'
init "$APP_ID" gw.example "$MANIFEST" onion || { cat "$T/out" >&2; die "init, onion endpoints"; }
grep -Eqx 'KEYD_HOST=a{56}\.onion' "$T/v/config/stack.env" || die "onion KEYD_HOST"
jq -e '.privacy_mode.verifier_url == .protocol_server_url' "$T/v/config/lunar.json" >/dev/null || die "onion manifest"
init "$APP_ID" gw-1.example.network || { cat "$T/out" >&2; die "init, tls endpoints"; }
jq -e '.privacy_mode.verifier_url == .protocol_server_url' "$T/v/config/lunar.json" >/dev/null || die "TLS manifest"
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
    ZKAPI_CHALLENGE_SENDER="$SENDER_A" ZKAPI_CHALLENGE_MAX_FEE_PER_GAS_WEI=3 \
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
run good "${SH[@]}" "$ROOT/deploy/docker/zkapi-run.sh" server || die "server"
grep -A1 '^arg --openrouter-api-base$' "$T/out" | grep -qxF 'arg http://keyd:18722' || die "private management URL"
grep -A1 '^arg --openrouter-inference-base$' "$T/out" | grep -qxF "arg https://$APP_ID-18714s.gw-1.example.network/v1" || die "public inference URL"
ok "private management and public inference"

# The deployment outside a confidential VM (docs/PLAIN.md): no dstack variable,
# the names and the certificate come from the operator.
PLAIN_MANIFEST=$(jq -c '.proof_setup = {setup_id: "dev"}' <<<"$MANIFEST")
# The sidecar image has OpenSSL. LibreSSL, as on macOS, cannot check a name.
mkdir "$T/ssl"
for candidate in "$(command -v openssl)" /opt/homebrew/bin/openssl /usr/local/opt/openssl/bin/openssl; do
  if [ -x "$candidate" ] && "$candidate" x509 -help 2>&1 | grep -q -- -checkhost; then
    ln -s "$candidate" "$T/ssl/openssl"
    break
  fi
done
# plain MANIFEST [NAME=VALUE...]: a first boot on fresh volumes. TLS ends in
# front unless the values say otherwise.
plain() {
  local manifest=$1
  shift
  rm -rf "$T/v"
  mkdir -p "$T"/v/{config,pki,tls,onion,tmp}
  env -u DSTACK_APP_ID -u DSTACK_GATEWAY_DOMAIN PATH="$T/ssl:$T/bin:$PATH" LUNAR_CONFIG_DIR="$T/v/config" \
    LUNAR_PKI_DIR="$T/v/pki" LUNAR_TLS_DIR="$T/v/tls" LUNAR_ONION_DIR="$T/v/onion" LUNAR_TMP_DIR="$T/v/tmp" \
    LUNAR_ENDPOINTS=plain KEYD_CONFIG='{}' LUNAR_HOST_RPC=rpc.gw.example LUNAR_HOST_SERVER=server.gw.example \
    LUNAR_HOST_KEYD=keyd.gw.example LUNAR_TLS_IN_FRONT=yes \
    LUNAR_MANIFEST_B64="$(printf '%s' "$manifest" | base64 | tr -d '\n')" \
    LUNAR_TRUSTED_B64="$(trusted "$manifest" | base64 | tr -d '\n')" "$@" \
    "${SH[@]}" "$ROOT/deploy/docker/sidecar.sh" init > "$T/out" 2>&1
}
plain_refused() { # plain_refused WHAT REASON MANIFEST [NAME=VALUE...]
  local what=$1 reason=$2
  shift 2
  if plain "$@"; then die "plain init accepted $what"; fi
  [ ! -e "$T/v/config/stack.env" ] || die "plain init wrote stack.env for $what"
  grep -q "^\[sidecar\] error: .*$reason" "$T/out" || { cat "$T/out" >&2; die "wrong reason for $what"; }
  ok "plain init refuses $what"
}
plain "$PLAIN_MANIFEST" || { cat "$T/out" >&2; die "plain init"; }
diff - "$T/v/config/stack.env" <<EOT || die "plain stack.env"
CHAIN_ID=11155111
VAULT=$VAULT
DEPLOY_BLOCK=7
PRICE_FEED=$VAULT
PRICE_FEED_DECIMALS=8
PRICE_MAX_AGE=3600
REQUEST_CHARGE_CAP=6
KEYD_HOST=keyd.gw.example
KEYD_BASE=https://keyd.gw.example
EOT
jq -e '.rpc_url == "https://rpc.gw.example" and .protocol_server_url == "https://server.gw.example"
  and .indexer_url == .protocol_server_url and .privacy_mode.verifier_url == .protocol_server_url
  and .privacy_mode.issuer_url == "https://keyd.gw.example"
  and .privacy_mode.openrouter_inference_base == "https://keyd.gw.example/v1"' "$T/v/config/lunar.json" >/dev/null \
  || die "plain manifest"
if [ -n "$(ls "$T/v/onion")" ] || [ -e "$T/v/config/onion-hosts" ]; then die "plain init made onion keys"; fi
grep -q 'no attestation: the operator can read prompts' "$T/out" || die "plain init does not say what it lacks"
openssl verify -CAfile "$T/v/pki/ca.crt" "$T/v/tls/leaf.crt" >/dev/null 2>&1 || die "plain init, TLS in front: the leaf"
for name in rpc server keyd; do
  openssl x509 -in "$T/v/tls/leaf.crt" -noout -text | grep -q "DNS:$name.gw.example" || die "plain leaf lacks $name"
done
ok "plain init takes the operator's names and needs no dstack variable"
cp -R "$T/v/config" "$T/plain"
run plain "${SH[@]}" "$ROOT/deploy/docker/zkapi-run.sh" server || { cat "$T/out" >&2; die "zkapi-run server, plain"; }
grep -A1 '^arg --openrouter-inference-base$' "$T/out" | grep -qxF 'arg https://keyd.gw.example/v1' || die "plain inference URL"
ok "serverd advertises the operator's inference name"

# The development proof setup is served on Sepolia only.
for chain in 1 31337 8453; do
  plain_refused "chain $chain with the development proof setup" "only Sepolia" "$(jq -c --argjson c "$chain" '.chain_id = $c' <<<"$PLAIN_MANIFEST")"
done
plain_refused "chain 1 with no proof setup named" "only Sepolia" "$(jq -c '.chain_id = 1' <<<"$MANIFEST")"
plain_refused "chain 1 with an empty setup id" "only Sepolia" "$(jq -c '.chain_id = 1 | .proof_setup.setup_id = ""' <<<"$PLAIN_MANIFEST")"
plain "$(jq -c '.chain_id = 1 | .proof_setup.setup_id = "ceremony-1"' <<<"$PLAIN_MANIFEST")" \
  || { cat "$T/out" >&2; die "the Sepolia rule reaches past the development setup"; }
ok "the chain rule is tied to the development setup"

plain_refused "one name for two origins" "three different names" "$PLAIN_MANIFEST" LUNAR_HOST_KEYD=server.gw.example
plain_refused "a missing name" "LUNAR_HOST_RPC" "$PLAIN_MANIFEST" LUNAR_HOST_RPC=
# shellcheck disable=SC2016
for bad in 'RPC.gw.example' 'rpc.gw.example.' '.gw.example' 'rpc..example' localhost 'rpc.gw.example:8443' 'rpc.gw.example/x' \
  '$(id).example' "rpc.gw.example${nl}x.example" "rpc.gw.example$nl"; do
  plain_refused "the name '$bad'" "LUNAR_HOST_RPC is not a host name" "$PLAIN_MANIFEST" LUNAR_HOST_RPC="$bad"
done
plain_refused "no certificate and no word on TLS" "no certificate" "$PLAIN_MANIFEST" LUNAR_TLS_IN_FRONT=
plain_refused "LUNAR_TLS_IN_FRONT=no" "no certificate" "$PLAIN_MANIFEST" LUNAR_TLS_IN_FRONT=no
plain_refused "a certificate without its key" "come together" "$PLAIN_MANIFEST" LUNAR_TLS_IN_FRONT= LUNAR_TLS_CERT_B64=eA==

if [ -x "$T/ssl/openssl" ]; then
  ssl=$T/ssl/openssl
  mkdir "$T/ca"
  # issue NAME CA SAN: a leaf of the test CA named CA, as a public CA would.
  issue() {
    [ -s "$T/ca/$2.key" ] || {
      "$ssl" ecparam -name prime256v1 -genkey -noout -out "$T/ca/$2.key"
      "$ssl" req -x509 -new -key "$T/ca/$2.key" -sha256 -days 2 -subj "/CN=test $2" \
        -addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign" -out "$T/ca/$2.crt"
    }
    "$ssl" ecparam -name prime256v1 -genkey -noout -out "$T/ca/$1.key"
    printf '[req]\nprompt = no\ndistinguished_name = dn\n[dn]\nCN = gw\n[leaf]\nbasicConstraints = critical, CA:FALSE\nsubjectAltName = %s\n' "$3" > "$T/ca/$1.cnf"
    "$ssl" req -new -key "$T/ca/$1.key" -config "$T/ca/$1.cnf" -out "$T/ca/$1.csr"
    "$ssl" x509 -req -in "$T/ca/$1.csr" -CA "$T/ca/$2.crt" -CAkey "$T/ca/$2.key" -set_serial "0x$("$ssl" rand -hex 8)" \
      -days 1 -sha256 -extfile "$T/ca/$1.cnf" -extensions leaf -out "$T/ca/$1.crt" 2>/dev/null
  }
  b64() { base64 < "$1" | tr -d '\n'; }
  own() { # own CERT KEY [CA]: the values of an operator's certificate
    echo LUNAR_TLS_IN_FRONT= "LUNAR_TLS_CERT_B64=$(b64 "$T/ca/$1.crt")" "LUNAR_TLS_KEY_B64=$(b64 "$T/ca/$2.key")" \
      "LUNAR_PUBLIC_CA_FILE=$T/ca/${3:-public}.crt"
  }
  issue three public DNS:rpc.gw.example,DNS:server.gw.example,DNS:keyd.gw.example
  issue wild public 'DNS:*.gw.example'
  issue two public DNS:rpc.gw.example,DNS:server.gw.example
  issue stranger private DNS:rpc.gw.example,DNS:server.gw.example,DNS:keyd.gw.example
  for cert in three wild; do
    read -r -a values <<<"$(own "$cert" "$cert")"
    plain "$PLAIN_MANIFEST" "${values[@]}" || { cat "$T/out" >&2; die "plain init with the operator's certificate ($cert)"; }
    for pair in "$cert.crt tls/leaf.crt" "$cert.key tls/leaf.key" "$cert.crt config/leaf.crt"; do
      cmp -s "$T/ca/${pair% *}" "$T/v/${pair#* }" || die "the operator's ${pair% *} is not the edge's ${pair#* }"
    done
    [ ! -e "$T/v/pki/ca.key" ] || die "plain init made a CA beside the operator's certificate"
  done
  ok "plain init installs the operator's certificate and key"
  read -r -a values <<<"$(own three wild)"
  plain_refused "a key of another certificate" "not the key" "$PLAIN_MANIFEST" "${values[@]}"
  read -r -a values <<<"$(own two two)"
  plain_refused "a certificate that lacks a name" "does not name keyd.gw.example" "$PLAIN_MANIFEST" "${values[@]}"
  read -r -a values <<<"$(own stranger stranger)"
  plain_refused "a certificate of a CA that is not public" "no public CA" "$PLAIN_MANIFEST" "${values[@]}"
  plain_refused "a certificate that is no PEM" "not a PEM certificate" "$PLAIN_MANIFEST" LUNAR_TLS_IN_FRONT= \
    LUNAR_TLS_CERT_B64=eA== LUNAR_TLS_KEY_B64=eA==
else
  echo "skip the operator's certificate (needs an openssl with x509 -checkhost, as the sidecar image has)"
fi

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

# A change of the signer account.
checkpoint() { # checkpoint SENDER [VAULT] [FROM_BLOCK]: as zkapi-challenged writes it
  jq -n --arg sender "$1" --arg vault "${2:-0xaa}" --argjson block "${3:-7}" '{sender: $sender, chain_id: 11155111,
    contract_address: $vault, from_block: $block, next_block: 9, last_block_hash: null, pending: {},
    detached_nonces: {"3": {"sender": "0x00"}}}'
}
challenger_as() {
  run good env ZKAPI_CHALLENGE_SENDER="$1" "${SH[@]}" "$ROOT/deploy/docker/zkapi-run.sh" challenger \
    || { cat "$T/out" >&2; die "challenger as $1"; }
}
cp_file=$T/data/challenges.json
checkpoint "$SENDER_A" > "$T/a.json"
cp "$T/a.json" "$cp_file"
challenger_as "${SENDER_A/a1/A1}"
cmp -s "$T/a.json" "$cp_file" || die "the checkpoint of the same account moved"
challenger_as "$SENDER_B"
[ ! -e "$cp_file" ] || die "the challenger would get another account's checkpoint"
cmp -s "$T/a.json" "$cp_file.$SENDER_A" || die "the old account's checkpoint is lost"
grep -qx "arg $SENDER_B" "$T/out" || die "the challenger did not start as the new account"
checkpoint "$SENDER_B" > "$cp_file"
challenger_as "$SENDER_A"
cmp -s "$T/a.json" "$cp_file" || die "the old account came back without its reserved nonces"
[ -f "$cp_file.$SENDER_B" ] || die "the second account's checkpoint is lost"
rm -f "$cp_file"*
for other in "0xbb 7" "0xaa 8"; do
  read -r -a fields <<<"$other"
  checkpoint "$SENDER_A" "${fields[@]}" > "$cp_file"
  challenger_as "$SENDER_B"
  [ -f "$cp_file" ] || die "the checkpoint of another deployment moved: $other"
done
echo '{"sender":' > "$cp_file"
challenger_as "$SENDER_B"
[ -f "$cp_file" ] || die "an unreadable checkpoint moved"
for bad in 0x1 "$SENDER_B${nl}$SENDER_B" "../$SENDER_B"; do
  if run good env ZKAPI_CHALLENGE_SENDER="$bad" "${SH[@]}" "$ROOT/deploy/docker/zkapi-run.sh" challenger; then
    die "challenger accepts the sender '$bad'"
  fi
done
rm -f "$cp_file"*
ok "challenger keeps one checkpoint per signer account"

# verify-images.sh, on a repository and a gh of the test.
mkdir -p "$T/repo/deploy/phala" "$T/repo/third_party/zkapi"
cp "$ROOT"/deploy/phala/{prepare.sh,render.sh,verify-images.sh,compose.yml} "$T/repo/deploy/phala/"
echo fixture > "$T/repo/third_party/zkapi/Cargo.toml"
git init -q "$T/repo"
git -C "$T/repo" add .
git -C "$T/repo" -c user.name=t -c user.email=t@example.invalid -c commit.gpgsign=false \
  commit -q --allow-empty -m release
git -C "$T/repo" -c tag.gpgsign=false tag v1.2.3
commit=$(git -C "$T/repo" rev-parse HEAD)
mkdir -p "$T/gh"
cat > "$T/gh/gh" <<'STUB'
#!/bin/sh
case "$1 $2" in
  "run list") echo '[{"databaseId":13,"headBranch":"v1.2.3"}]'; exit ;;
  "run download") [ "$3" = 13 ] && cp -R "$BUNDLE/." "$9/"; exit ;;
esac
printf '%s\n' "$*" >> "$GH_LOG"
case "$3" in *"${GH_REFUSES:-none}"*) exit 1 ;; esac
image=${3#oci://}
echo "${GH_NAME:-${image%@*}}"
STUB
chmod +x "$T/gh/gh"
for name in SIDECAR ZKAPI SIGNER KEYD ATTEST EDGE; do
  echo "$name=sha256:$(printf '%s' "$name" | sha256sum | cut -d' ' -f1)"
done > "$T/images.env"
verify_images() { # verify_images TAG IMAGES_ENV [NAME=VALUE...]
  local tag=$1 images=$2
  shift 2
  : > "$T/gh.log"
  env PATH="$T/gh:$PATH" LUNAR_REPO=dmarzzz/LunarLLMGateway GH_LOG="$T/gh.log" "$@" \
    bash "$T/repo/deploy/phala/verify-images.sh" "$tag" "$images" > "$T/out" 2>&1
}
verify_images v1.2.3 "$T/images.env" || { cat "$T/out" >&2; die "verify-images"; }
[ "$(wc -l < "$T/gh.log")" -eq 6 ] || die "verify-images did not check six images"
for part in "oci://ghcr.io/dmarzzz/lunar-keyd@$(sed -n 's/^KEYD=//p' "$T/images.env") " \
  "--repo dmarzzz/LunarLLMGateway " "--source-ref refs/tags/v1.2.3 " "--source-digest $commit " \
  "--signer-digest $commit " "--deny-self-hosted-runners " \
  "--signer-workflow dmarzzz/LunarLLMGateway/.github/workflows/images.yml "; do
  grep -qF -- "$part" "$T/gh.log" || die "verify-images does not pass $part"
done
verify_images v1.2.3 "$T/images.env" LUNAR_REPO=MyOrg/Gateway || die "verify fork"
grep -qF "oci://ghcr.io/myorg/lunar-keyd@" "$T/gh.log" || die "wrong package owner"
grep -qF -- "--repo MyOrg/Gateway " "$T/gh.log" || die "wrong signer repository"
if verify_images v1.2.3 "$T/images.env" GH_REFUSES=lunar-edge@; then die "verify-images accepts an image without an attestation"; fi
if verify_images v1.2.3 "$T/images.env" GH_NAME=ghcr.io/dmarzzz/lunar-edge; then die "verify-images accepts an image under another name"; fi
grep -v '^EDGE=' "$T/images.env" > "$T/five.env"
if verify_images v1.2.3 "$T/five.env"; then die "verify-images accepts five images"; fi
bundle="$T/bundle"
mkdir -p "$bundle/run/phala"
cp "$T/images.env" "$bundle/"
(
  cd "$T/repo"
  export LUNAR_REPO=MyOrg/Gateway GH_LOG="$T/gh.log" BUNDLE="$bundle"
  deploy/phala/render.sh "$bundle/images.env"
  deploy/phala/render.sh --cpu "$bundle/images.env"
  grep -q 'ghcr.io/myorg/lunar-keyd@' run/phala/compose.yml || die "wrong fork owner"
  grep -q '18722/readyz' run/phala/compose.yml || die "missing upstream probe"
  grep -q '18722/healthz' run/phala/compose.cpu.yml || die "wrong CPU probe"
  cp run/phala/*.yml "$bundle/run/phala/"
  PATH="$T/gh:$PATH" deploy/phala/prepare.sh v1.2.3
  echo '# changed' >> "$bundle/run/phala/compose.yml"
  if PATH="$T/gh:$PATH" deploy/phala/prepare.sh v1.2.3 > "$T/out" 2>&1; then die "accepted mismatched compose"; fi
)
ok "prepare verifies the tagged fork build and rejects a different compose"

# The plain render: the same template without the dstack parts.
(cd "$T/repo" && LUNAR_REPO=MyOrg/Gateway deploy/phala/render.sh --plain "$T/images.env") > "$T/out" 2>&1 \
  || { cat "$T/out" >&2; die "render --plain"; }
python3 - "$T/repo/run/phala" "$ROOT/deploy/phala" > "$T/plain.env" <<'PY' || die "the plain render"
import re, sys, yaml
run, deploy = sys.argv[1:]
phala = open(run + "/compose.yml").read()
plain = open(run + "/compose.plain.yml").read()
for word in ("#plain", ">>> dstack", "<<< dstack", "LUNAR_HOST_", "--attest=none"):
    assert word not in phala, "the Phala render holds " + word
for word in ("#plain", "dstack", "DSTACK", "vllm:", "__"):
    assert word not in plain, "the plain render holds " + word
assert "the operator can read prompts" in plain.split("\n\n")[0], "the plain render does not say what it is"
p, d = yaml.safe_load(phala)["services"], yaml.safe_load(plain)["services"]
assert set(p) - set(d) == {"attest", "onion", "vllm"} and set(d) <= set(p), sorted(d)
assert d["init"]["environment"]["LUNAR_ENDPOINTS"] == "plain" and p["init"]["environment"]["LUNAR_ENDPOINTS"] == "tls"
assert "--attest=none" in d["edge"]["command"] and "--attest=attest:18723" in p["edge"]["command"]
assert [a for a in d["edge"]["command"] if not a.startswith("--attest=")] == \
    [a for a in p["edge"]["command"] if not a.startswith("--attest=")]
assert "attest" not in d["edge"]["depends_on"] and "attest" in p["edge"]["depends_on"]
for name in d:
    if name not in ("init", "keyd", "edge"):
        assert d[name] == p[name], name + " differs between the renders"
# Every variable of the plain render is in one of the two example files.
known = set(re.findall(r"^#?([A-Z0-9_]+)=", open(deploy + "/env.example").read() + open(deploy + "/env.plain.example").read(), re.M))
used = set(re.findall(r"\$\{([A-Z0-9_]+)", "\n".join(l for l in plain.split("\n") if not l.lstrip().startswith("#"))))
assert used <= known, "not in an example file: %s" % sorted(used - known)
# init's environment as docker compose would pass it, from the values below.
for name, value in d["init"]["environment"].items():
    m = re.fullmatch(r"\$\{([A-Z0-9_]+)(:-)?\}", value)
    print("%s=%s" % (name, "@" + m.group(1) if m else value))
PY
# The start-up script under exactly the variables that the plain render passes.
rm -rf "$T/v"
mkdir -p "$T"/v/{config,pki,tls,onion,tmp}
# shellcheck source=/dev/null
keyd_example=$(set -a; . "$ROOT/deploy/phala/env.plain.example"; printf '%s' "$KEYD_CONFIG")
values=()
while IFS='=' read -r name value; do
  case "$value" in
    @LUNAR_MANIFEST_B64) value=$(printf '%s' "$PLAIN_MANIFEST" | base64 | tr -d '\n') ;;
    @LUNAR_TRUSTED_B64) value=$(trusted "$PLAIN_MANIFEST" | base64 | tr -d '\n') ;;
    @LUNAR_HOST_*) value=$(tr 'A-Z_' 'a-z-' <<<"${value#@LUNAR_HOST_}").gw.example ;;
    @LUNAR_TLS_IN_FRONT) value=yes ;;
    @KEYD_CONFIG) value=$keyd_example ;;
    @*) value= ;;
  esac
  values+=("$name=$value")
done < "$T/plain.env"
env -i PATH="$T/bin:$PATH" LUNAR_CONFIG_DIR="$T/v/config" LUNAR_PKI_DIR="$T/v/pki" LUNAR_TLS_DIR="$T/v/tls" \
  LUNAR_ONION_DIR="$T/v/onion" LUNAR_TMP_DIR="$T/v/tmp" "${values[@]}" \
  "${SH[@]}" "$ROOT/deploy/docker/sidecar.sh" init > "$T/out" 2>&1 || { cat "$T/out" >&2; die "init under the plain render's variables"; }
grep -qx 'KEYD_HOST=keyd.gw.example' "$T/v/config/stack.env" || die "plain render: KEYD_HOST"
jq -e '.listen == "0.0.0.0:18722" and .state_dir == "/data" and .upstream_key_env == "KEYD_UPSTREAM_KEY"' \
  "$T/v/config/keyd.json" >/dev/null || die "plain render: keyd.json"
ok "the plain render drops the dstack parts and its init starts with no dstack variable"
for file in docs/PLAIN.md deploy/phala/env.plain.example deploy/phala/render.sh; do
  tr '\n#' '  ' < "$ROOT/$file" | tr -s ' ' | grep -q 'the operator can read prompts' \
    || die "$file does not say that the operator can read prompts"
done
tr '\n' ' ' < "$ROOT/docs/PLAIN.md" | grep -q 'has not been run on a public chain' || die "docs/PLAIN.md does not say that it was not run"
ok "every description of the plain mode says that the operator can read prompts"
if verify_images v9.9.9 "$T/images.env"; then die "verify-images accepts an unknown tag"; fi
git -C "$T/repo" -c user.name=t -c user.email=t@example.invalid -c commit.gpgsign=false \
  commit -q --allow-empty -m later
if verify_images v1.2.3 "$T/images.env"; then die "verify-images accepts another checkout than the tag"; fi
ok "verify-images checks every digest against repository, workflow, tag and commit"

# clientd.sh: the client trusts the gateway's CA only.
cat > "$T/clientd" <<'STUB'
#!/bin/sh
echo "started $$ file=$SSL_CERT_FILE dir=$SSL_CERT_DIR"
for dir in /etc/ssl/certs /etc/pki/tls/certs /etc/security/certificates; do
  for f in "$dir"/*; do [ ! -e "$f" ] || echo "public CA $f"; done
done
grep '^CapEff' /proc/self/status
printf 'arg %s\n' "$@"
# A fork has no death signal of its own, so this process must become setpriv.
[ "$1" != dump ] || exec setpriv --dump
exit 7
STUB
chmod +x "$T/clientd"
echo CA > "$T/ca.crt"
MODE=serve
clientd() { # clientd [NAME=VALUE...]: the wrapper, its output in $T/out
  env LUNAR_CLIENTD="$T/clientd" SSL_CERT_FILE="$T/ca.crt" "$@" \
    "$ROOT/deploy/phala/clientd.sh" "$MODE" 'a b' > "$T/out" 2>&1
}
clientd_refuses() {
  local what=$1
  shift
  if clientd "$@"; then die "clientd.sh accepts $what"; fi
  ! grep -q '^started' "$T/out" || die "clientd.sh started the client with $what"
  grep -q '^\[clientd.sh\] error: ' "$T/out" || { cat "$T/out" >&2; die "clientd.sh: no reason for $what"; }
}
clientd_refuses "no CA" SSL_CERT_FILE=
clientd_refuses "a relative CA path" SSL_CERT_FILE=ca.crt
clientd_refuses "a missing CA" SSL_CERT_FILE="$T/none.crt"
clientd_refuses "no client" LUNAR_CLIENTD=
mkdir "$T/nons"
printf '#!/bin/sh\nexit 1\n' > "$T/nons/unshare"
chmod +x "$T/nons/unshare"
clientd_refuses "a system without private mounts" PATH="$T/nons:$PATH"
ok "clientd.sh fails closed"
if unshare --user --map-current-user --keep-caps --mount -- mount -t tmpfs -o ro none /etc 2>/dev/null; then
  [ ! -s /etc/ssl/certs/ca-certificates.crt ] \
    || clientd_refuses "a CA in the system directory" SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt
  code=0
  clientd SSL_CERT_DIR=/etc/ssl/certs || code=$?
  [ "$code" = 7 ] || { cat "$T/out" >&2; die "clientd.sh lost the exit status: $code"; }
  grep -q "^started [0-9]* file=$T/ca.crt dir=/nonexistent\$" "$T/out" || { cat "$T/out" >&2; die "clientd.sh environment"; }
  ! grep '^public CA' "$T/out" || die "clientd.sh leaves public CAs"
  grep -Eq '^CapEff:[[:space:]]0+$' "$T/out" || die "clientd.sh leaves capabilities"
  grep -qx 'arg a b' "$T/out" || die "clientd.sh arguments"
  MODE=dump clientd || die "clientd.sh dump"
  grep -qi 'death signal: \[none\]' "$T/out" || die "clientd.sh ties the client to a shell"
  # As a child of lunarproxy: the same pid, and it dies with lunarproxy.
  cp "$(command -v bash)" "$T/bin/lunarproxy"
  # shellcheck disable=SC2016
  env LUNAR_CLIENTD="$T/clientd" SSL_CERT_FILE="$T/ca.crt" "$T/bin/lunarproxy" -c \
    '"$1" dump & pid=$!; wait "$pid" || true; echo "child $pid"' lunarproxy "$ROOT/deploy/phala/clientd.sh" > "$T/out" 2>&1
  [ "$(sed -n 's/^child //p' "$T/out")" = "$(sed -n 's/^started \([0-9]*\) .*/\1/p' "$T/out")" ] \
    || { cat "$T/out" >&2; die "clientd.sh changed the pid"; }
  grep -qi 'death signal.*term' "$T/out" || { cat "$T/out" >&2; die "clientd.sh lost the death signal"; }
  ok "clientd.sh hides the public CAs"
  # The real companion, if a public site answers at all: it must accept the
  # site's certificate without the wrapper and refuse it within.
  walletd=$ROOT/run/bin/zkapi-walletd
  if [ -x "$walletd" ] && curl -fsS -m 10 -o /dev/null https://example.com/ 2>/dev/null; then
    fetch=(client --deployment https://example.com/ --listen 127.0.0.1:0 --state-dir "$T/walletd"
      --proof-setup-dir "$ROOT/third_party/zkapi/protocol/setup/v2-concession-dev")
    client=(env LUNAR_CLIENTD="$walletd" SSL_CERT_FILE="$T/real-ca.crt" SSL_CERT_DIR=/nonexistent)
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj /CN=test -days 1 \
      -keyout "$T/real-ca.key" -out "$T/real-ca.crt" 2>/dev/null
    "${client[@]}" timeout 30 "$walletd" "${fetch[@]}" > "$T/out" 2>&1 || true
    grep -q 'invalid deployment manifest' "$T/out" || { cat "$T/out" >&2; die "control: the companion did not reach the site"; }
    "${client[@]}" timeout 30 "$ROOT/deploy/phala/clientd.sh" "${fetch[@]}" > "$T/out" 2>&1 || true
    grep -q 'failed to fetch deployment manifest' "$T/out" || { cat "$T/out" >&2; die "the companion trusts a public CA"; }
    ok "the real companion refuses a public certificate under clientd.sh"
  else
    echo "skip the real companion (needs run/bin/zkapi-walletd and https://example.com)"
  fi
else
  echo "skip clientd.sh's mounts (this system refuses them to users)"
fi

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

  # The real challenger, on the database bound above. The stub's place is taken
  # by a wrapper with a free status port, as a local stack may use 18725.
  if [ -x "$ROOT/run/bin/zkapi-challenged" ]; then
    cp "$ROOT/run/deploy/trusted.json" "$T/real/"
    real_vault=$(jq -r .trusted_deployment.contract_address "$T/real/trusted.json" | tr 'A-F' 'a-f')
    real_chain=$(jq -r .trusted_deployment.chain_id "$T/real/trusted.json")
    sed -i -e "s/^VAULT=.*/VAULT=$real_vault/" -e "s/^CHAIN_ID=.*/CHAIN_ID=$real_chain/" "$T/real/stack.env"
    cat > "$T/bin/zkapi-challenged" <<STUB
#!/bin/sh
for arg; do
  shift
  [ "\$arg" != 127.0.0.1:18725 ] || arg=127.0.0.1:0
  set -- "\$@" "\$arg"
done
exec timeout 5 "$ROOT/run/bin/zkapi-challenged" "\$@"
STUB
    real_challenger() { # real_challenger SENDER: runs until it exits, 5 s at most
      run real ZKAPI_PROOF_SETUP_DIR="$ROOT/third_party/zkapi/protocol/setup/v2-concession-dev" RUST_LOG=info \
        ZKAPI_CHALLENGE_SENDER="$1" "${SH[@]}" "$ROOT/deploy/docker/zkapi-run.sh" challenger || true
    }
    checkpoint "$SENDER_A" "$real_vault" | jq --argjson chain "$real_chain" '.chain_id = $chain
      | .detached_nonces = {} | .from_block = 8' > "$cp_file"
    real_challenger "$SENDER_B"
    grep -q 'checkpoint belongs to another deployment' "$T/out" \
      || { cat "$T/out" >&2; die "the real challenger accepts another deploy block"; }
    jq '.from_block = 7' "$cp_file" > "$T/real/cp" && mv "$T/real/cp" "$cp_file"
    real_challenger "$SENDER_B"
    grep -q 'challenge status listening' "$T/out" || { cat "$T/out" >&2; die "the real challenger does not start as a new account"; }
    [ -f "$cp_file.$SENDER_A" ] || die "the real challenger's old checkpoint is lost"
    real_challenger "$SENDER_A"
    grep -q 'challenge status listening' "$T/out" || { cat "$T/out" >&2; die "the real challenger does not take the old account's checkpoint back"; }
    [ -f "$cp_file" ] || die "the old account's checkpoint did not come back"
    ok "the real challenger starts after a change of the signer account"
  else
    echo "skip the real challenger (needs run/bin/zkapi-challenged)"
  fi
else
  echo "skip db-init with the real zkapi (needs run/bin/zkapi, run/deploy/trusted.json and flock)"
fi

# Phala keeps an earlier SSH service on updates and enables public logs by default.
check_deploy() {
  awk '
    /^ *```/ { code = !code; next }
    !code { next }
    { line = line $0; if (sub(/\\$/, " ", line)) next }
    line ~ /^ *phala (deploy|cvms create) / {
      n++
      if (line !~ / --no-dev-os( |$)/ || line !~ / --no-public-logs( |$)/ ||
          line ~ / --(dev|dev-os|public-logs)( |$)/) { print line; bad = 1 }
    }
    { line = "" }
    END { exit (n < 4 || bad) }
  ' "$1"
}
check_deploy "$ROOT/docs/PHALA.md" >&2 || die "check Phala SSH and log flags"
for flag in dev-os public-logs; do
  sed "s/ --no-$flag / --$flag /" "$ROOT/docs/PHALA.md" > "$T/runbook.md"
  ! check_deploy "$T/runbook.md" >/dev/null || die "missed --$flag"
done
ok "Phala commands disable SSH and public logs"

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

  # check-public.sh: a private path may only be refused.
  public() { bash "$ROOT/deploy/phala/check-public.sh" "$@" > "$T/out" 2>&1; }
  for code in 404 403; do
    echo "{\"code\":$code,\"body\":{}}" > "$T/reply"
    public "http://127.0.0.1:$port" "http://127.0.0.1:$port/" || { cat "$T/out" >&2; die "check-public fails on $code"; }
  done
  grep -q 'all 34 requests on 2 origins were refused' "$T/out" || { cat "$T/out" >&2; die "check-public did not ask every path"; }
  for code in 200 204 301 401 405 502 503; do
    echo "{\"code\":$code,\"body\":{}}" > "$T/reply"
    if public "http://127.0.0.1:$port"; then die "check-public passes a private path that answers $code"; fi
    grep -q "^FAIL GET http://127.0.0.1:$port/v1/keys: HTTP $code" "$T/out" || { cat "$T/out" >&2; die "check-public does not name the path on $code"; }
  done
  if public http://127.0.0.1:1; then die "check-public passes a gateway that does not answer"; fi
  code=0
  public || code=$?
  [ "$code" = 2 ] || die "check-public without an origin"
  ok "check-public passes only refusals"
else
  echo "skip the health checks (needs node)"
fi
echo "all passed"
