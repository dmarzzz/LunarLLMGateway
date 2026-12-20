#!/usr/bin/env bash
# Run the real startup scripts against throwaway state and fake backends.
set -euo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp"/{scripts,deploy/local,run/{bin,chain,deploy,secrets,zkapi,ca}}
cp scripts/ob "$tmp/scripts/"
cp scripts/{chain-up,stack-up}.sh "$tmp/scripts/"
cp deploy/local/{stack.lib.sh,stack.env,chain.env} "$tmp/deploy/local/"
cd "$tmp"
export PATH="$PWD/run/bin:$PATH"

cat > run/bin/stub <<'STUB'
#!/usr/bin/env bash
case "${0##*/}" in
  uname) echo Linux ;;
  cat) if [[ $1 == /proc/*/comm ]]; then echo anvil; else exec /bin/cat "$@"; fi ;;
  cast) if [ "$1" = chain-id ]; then echo 31337; else [ "${RPC_OK:-}" ] && echo 0x1; fi ;;
  systemctl) [ "${ACTIVE:-}" ] ;;
  node) echo 0x1234 ;;
  curl) echo '{"result":"0x7a69"}' ;;
  zkapi-clientd) echo --deployment-manifest ;;
  *) exit 1 ;;
esac
STUB
chmod +x run/bin/stub
for tool in uname cat cast node curl anvil forge go npm ss setsid systemctl zkapi{,-clientd,-indexerd,-challenged}; do
  ln -s stub "run/bin/$tool"
done
for script in chain-down stack-down local-ca; do echo : > "scripts/$script.sh"; done

# An uninitialized submodule must never replace a remote source tree.
for tool in ssh rsync; do
  printf '#!/bin/sh\necho %s >> calls\n' "$tool" > "run/bin/$tool"
  chmod +x "run/bin/$tool"
done
export OB_HOST=fixture
if scripts/ob --sync true > log 2>&1 || ! grep -q 'missing fork' log || [ -e calls ]; then exit 1; fi
scripts/ob true
[ "$(cat calls)" = ssh ] || exit 1
echo 'PASS: empty submodule refused before SSH, ordinary commands skip sync'

echo $$ > run/anvil.pid
echo 'ZKAPI_PROOF_SETUP_DIR=.' > run/zkapi.env
printf '0x%040d\n' 1 > run/deploy/price-feed.addr
printf '{"chain_id":31337,"deploy_block":1,"contract_address":"0x%040d"}\n' 1 > run/deploy/lunar.json
for f in run/{chain/anvil-state.json,secrets/{zkapi,operator}.env,deploy/trusted.json,ca/{ca.crt,leaf.crt,leaf.key},zkapi/{server.db,deployment.sha}}; do
  echo original > "$f"
done

refuses() {
  if bash "scripts/$1-up.sh" "${@:3}" > log 2>&1 || ! grep -qF "$2" log; then
    cat log >&2
    exit 1
  fi
  for f in run/{chain/anvil-state.json,secrets/{zkapi,operator}.env,deploy/trusted.json,zkapi/server.db}; do
    grep -qx original "$f"
  done
}

cp run/deploy/lunar.json original-manifest
RPC_OK=1 bash scripts/chain-up.sh > log
cmp original-manifest run/deploy/lunar.json
ACTIVE=1 refuses chain 'stop the gateway services' --fresh
refuses chain 'cannot verify the existing vault'
refuses stack 'does not match trusted.json'
rm run/zkapi/deployment.sha
refuses stack 'does not match trusted.json'
# After an explicit reset only the writer lock survives. Stop at the stubbed build.
touch run/zkapi/server.db.server-writer.lock
mv run/zkapi/server.db run/saved-db
if bash scripts/stack-up.sh > log 2>&1 || ! grep -q 'go build' log; then cat log >&2; exit 1; fi
[ -s run/zkapi/deployment.sha ]
mv run/saved-db run/zkapi/server.db
rm run/deploy/lunar.json
refuses chain 'missing'
# Stop before a fresh install. Only an explicit reset may reach this point.
echo 'exit 77' > scripts/local-ca.sh
rc=0
bash scripts/chain-up.sh --fresh || rc=$?
[ "$rc" = 77 ] && [ ! -e run/chain/anvil-state.json ] && [ ! -e run/zkapi/server.db ] || exit 1
echo 'PASS: startup preserves state on RPC or manifest errors, only --fresh resets it'
