#!/usr/bin/env bash
# vault.sh: deploy our zkAPI vault on Sepolia and write everything a Phala
# deployment needs. The Sepolia counterpart of scripts/chain-up.sh: the same
# Deploy.s.sol, --finalize and deployment-profile.mjs steps, without anvil.
# Input:  run/phala/secrets/deployer.env (0600) with
#           DEPLOYER_PRIVATE_KEY  funded with Sepolia ETH, pays the deployment
#           ZKAPI_RPC_URL         Sepolia RPC of the operator services
#           OWNER, TREASURY       the vault's owner and treasury addresses
#           PUBLIC_RPC_URL        optional; RPC relayed to wallets
# Output: run/phala/{deployment,trusted,lunar}.json and
#         run/phala/secrets/phala.env (0600), the CVM's encrypted environment
# Spends Sepolia ETH once. Safe to run again: a broadcast deployment is never
# repeated, only finalized, and existing secrets are kept.
# LUNAR_PHALA_OUT selects a separate vault directory in place of run/phala.
set -euo pipefail
umask 077

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
Z=$ROOT/third_party/zkapi
BIN=${ZKAPI_BIN_DIR:-$Z/target/release}
# Resolve before changing directories for Forge and the manifest checks.
OUT=$(realpath -m "${LUNAR_PHALA_OUT:-$ROOT/run/phala}")
SECRETS=$OUT/secrets
PENDING=$OUT/deployment.json.pending

CHAIN_ID=11155111
DEPLOYMENT_ID=${DEPLOYMENT_ID:-lunar-phala-sepolia}
CONFIRMATIONS=${CONFIRMATIONS:-64}
# The vault parameters of the fork's own Sepolia deployment.
REQUEST_CHARGE_CAP=50000
MIN_DEPOSIT=1000000
CHALLENGE_PERIOD_SECONDS=43200
NOTE_TTL_SECONDS=2592000
MAX_PAUSE_DURATION_SECONDS=604800
SETTLEMENT_WINDOW_SECONDS=14705 # deploy/phala/compose.yml x-lease: 300 + 5 + 14400
FRESH_SLOT_GAS=110000           # EIP-8037 on Sepolia
# forge estimates gas in its own EVM, which does not know Sepolia's price of
# new state: on 2026-12-20 the node wanted 26.0M gas for a deployment that
# forge put at 3.6M, and all three ran out of gas. Percent of forge's estimate.
GAS_ESTIMATE_MULTIPLIER=${GAS_ESTIMATE_MULTIPLIER:-1000}
# Chainlink ETH/USD on Sepolia.
PRICE_FEED=0x694AA1769357215DE4FAC081bf1f309aDC325306

log() { echo "[vault] $*"; }
die() { echo "[vault] error: $*" >&2; exit 1; }

case "${1:-}" in
  '') ;;
  -h|--help) sed -n '2,17p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
  *) echo "usage: vault.sh" >&2; exit 2 ;;
esac
[ "$(uname -s)" = Linux ] || die "requires Linux"
for t in forge cast node openssl jq go base64; do
  command -v "$t" >/dev/null 2>&1 || die "missing on PATH: $t"
done
[ -f "$Z/Cargo.toml" ] || die "run git submodule update --init third_party/zkapi"
mkdir -p "$SECRETS" "$OUT/logs"
chmod 700 "$SECRETS"
[ -s "$SECRETS/deployer.env" ] || die "missing $SECRETS/deployer.env (see --help)"
# shellcheck source=/dev/null
source "$SECRETS/deployer.env"
for v in DEPLOYER_PRIVATE_KEY ZKAPI_RPC_URL OWNER TREASURY; do
  [ -n "${!v:-}" ] || die "deployer.env has no $v"
done
PUBLIC_RPC_URL=${PUBLIC_RPC_URL:-https://ethereum-sepolia-rpc.publicnode.com}
for v in OWNER TREASURY; do
  [[ "${!v}" =~ ^0x[0-9a-fA-F]{40}$ ]] || die "$v is not an address"
done
# For cast. forge script and expected-codehashes.mjs take it only as a flag.
export ETH_RPC_URL=$ZKAPI_RPC_URL
[ "$(cast chain-id)" = "$CHAIN_ID" ] || die "ZKAPI_RPC_URL is not Sepolia ($CHAIN_ID)"

# The CPU and GPU services come from the verified images. Only the local
# signing-keys command needs a native build on the operator machine.
if [ -z "${ZKAPI_BIN_DIR:-}" ]; then
  (cd "$Z" && cargo build --locked --release --features zkapi-proof/dev-setup -p zkapi-cli --bin zkapi)
fi
[ -x "$BIN/zkapi" ] || die "missing $BIN/zkapi"

# Secrets, made once.
if [ ! -s "$SECRETS/seeds.env" ]; then
  printf 'ZKAPI_STATE_SEED=0x%s\nZKAPI_CLEAR_SEED=0x%s\n' "$(openssl rand -hex 31)" "$(openssl rand -hex 31)" > "$SECRETS/seeds.env.tmp"
  mv "$SECRETS/seeds.env.tmp" "$SECRETS/seeds.env"
fi
if [ ! -s "$SECRETS/operator.env" ]; then
  wallet=$(cast wallet new --json)
  {
    printf 'KEYD_MANAGEMENT_KEY=%s\n' "$(openssl rand -hex 32)"
    printf 'ZKAPI_CHALLENGE_PRIVATE_KEY=%s\n' "$(jq -r '.[0].private_key' <<<"$wallet")"
    printf 'ZKAPI_CHALLENGE_SENDER=%s\n' "$(jq -r '.[0].address' <<<"$wallet")"
  } > "$SECRETS/operator.env.tmp"
  unset wallet
  mv "$SECRETS/operator.env.tmp" "$SECRETS/operator.env"
fi

# (1) The contracts. Once the broadcast started, its log is the only record of
# what was sent, so it is never repeated by this script.
if [ ! -s "$OUT/deployment.json" ] && [ ! -s "$PENDING" ]; then
  [ ! -e "$OUT/broadcast" ] || die "an earlier broadcast did not finish; inspect $OUT/broadcast and $OUT/logs/deploy.log before retrying"
  # shellcheck source=/dev/null
  (set -a; . "$SECRETS/seeds.env"; set +a; "$BIN/zkapi" signing-keys) > "$OUT/signing-keys.json"
  log "deploying the vault (forge build takes about 4 minutes when cold)"
  (
    cd "$Z/demo/contracts"
    STATE_SIGNING_KEY_X=$(jq -er .state_signing_key.x "$OUT/signing-keys.json")
    STATE_SIGNING_KEY_Y=$(jq -er .state_signing_key.y "$OUT/signing-keys.json")
    CLEARANCE_SIGNING_KEY_X=$(jq -er .clearance_signing_key.x "$OUT/signing-keys.json")
    CLEARANCE_SIGNING_KEY_Y=$(jq -er .clearance_signing_key.y "$OUT/signing-keys.json")
    export STATE_SIGNING_KEY_X STATE_SIGNING_KEY_Y CLEARANCE_SIGNING_KEY_X CLEARANCE_SIGNING_KEY_Y \
      PRIVATE_KEY=$DEPLOYER_PRIVATE_KEY OWNER TREASURY CHAIN_ID REQUEST_CHARGE_CAP MIN_DEPOSIT \
      CHALLENGE_PERIOD_SECONDS NOTE_TTL_SECONDS MAX_PAUSE_DURATION_SECONDS GASLESS=0 ALLOW_DEV_SETUP=1 \
      SETUP_MANIFEST=$Z/protocol/setup/v2-concession-dev/manifest.json \
      OUTPUT_PATH=$Z/.demo/lunar-phala.json FOUNDRY_BROADCAST=$OUT/broadcast
    # Deploy.s.sol may write under the fork's .demo only.
    mkdir -p "$Z/.demo"
    forge build
    forge script script/Deploy.s.sol --rpc-url "$ZKAPI_RPC_URL" --broadcast \
      --gas-estimate-multiplier "$GAS_ESTIMATE_MULTIPLIER"
  ) > "$OUT/logs/deploy.log" 2>&1 || { tail -n 40 "$OUT/logs/deploy.log" >&2; die "Deploy.s.sol failed; see $OUT/logs/deploy.log"; }
  mv "$Z/.demo/lunar-phala.json.pending" "$PENDING"
fi
unset DEPLOYER_PRIVATE_KEY

# (2) Finalize: the code hashes on chain are the ones we built, after enough
# confirmations (64 blocks, about 13 minutes).
if [ ! -s "$OUT/deployment.json" ]; then
  receipts=$OUT/broadcast/Deploy.s.sol/$CHAIN_ID/run-latest.json
  last=$(($(jq -r '[.receipts[].blockNumber] | last' "$receipts")))
  log "waiting for $CONFIRMATIONS confirmations of block $last"
  until [ "$(cast block-number)" -ge "$((last + CONFIRMATIONS))" ]; do sleep 12; done
  # An ob sync wipes the fork's build output; the artifacts are compared here.
  [ -d "$Z/demo/contracts/out" ] || (cd "$Z/demo/contracts" && forge build) > "$OUT/logs/build.log" 2>&1
  (cd "$Z" && node scripts/expected-codehashes.mjs --artifacts "$Z/demo/contracts/out" \
    --deployment "$PENDING" --rpc "$ZKAPI_RPC_URL" --finalize "$OUT/deployment.json" \
    --broadcast-log "$receipts" --confirmations "$CONFIRMATIONS") > "$OUT/logs/finalize.log" 2>&1 \
    || { tail -n 40 "$OUT/logs/finalize.log" >&2; die "expected-codehashes.mjs --finalize failed"; }
fi

# (3) The operator and client manifests. The URLs are placeholders: the CVM's
# init service fills in its own, which nobody knows before the deployment.
url=https://set-by-init.invalid
sed -e "s|https://127.0.0.1:__[A-Z_]*_PORT__|$url|g" -e "s|__PRICE_FEED__|$PRICE_FEED|g" \
  -e "s|__SETTLEMENT_WINDOW_SECONDS__|$SETTLEMENT_WINDOW_SECONDS|g" "$ROOT/deploy/local/lunar.base.json" \
  | jq --argjson chain "$CHAIN_ID" --argjson gas "$FRESH_SLOT_GAS" '.chain_id = $chain | .fresh_slot_gas = $gas | .limitations = [
      "LunarLLMGateway on Sepolia: test money only.",
      "The vault uses the single-party dev proving setup, which may have an undestroyed trapdoor.",
      "Inference keys are issued directly by the operator'\''s keyd (ephemeral_key_source direct), not by an OA org.",
      "Deposits are permissionless and no application-enforced deposit or TVL cap exists."]' > "$OUT/lunar.base.json"
! grep -q '__[A-Z_]*__' "$OUT/lunar.base.json" || die "unrendered placeholder in $OUT/lunar.base.json"
profile_args=(--finalized "$OUT/deployment.json" --deployment-id "$DEPLOYMENT_ID" --rpc-url "$url"
  --protocol-server-url "$url" --indexer-url "$url" --verifier-url "$url" --inference-base "$url/v1"
  --price-feed "$PRICE_FEED" --settlement-window-seconds "$SETTLEMENT_WINDOW_SECONDS" --fresh-slot-gas "$FRESH_SLOT_GAS")
node "$Z/scripts/deployment-profile.mjs" "${profile_args[@]}" --format trusted --out "$OUT/trusted.json"
node "$Z/scripts/deployment-profile.mjs" "${profile_args[@]}" --format clientd \
  --base "$OUT/lunar.base.json" --out "$OUT/lunar.json"
# clientd's own loader accepts it (as scripts/chain-up.sh clientd_check).
virtual=$Z/zkapi-clientd/cmd/lunar-manifest-check/main.go
printf '{"Replace":{"%s":"%s"}}\n' "$virtual" "$ROOT/deploy/local/manifest-check/main.go" > "$OUT/overlay.json"
(cd "$Z/zkapi-clientd" && go run -overlay "$OUT/overlay.json" "$virtual" "$OUT/lunar.json" "$CHAIN_ID") \
  > "$OUT/logs/manifest-check.log" 2>&1 || { cat "$OUT/logs/manifest-check.log" >&2; die "zkapi-clientd refuses $OUT/lunar.json"; }
rm -f "$OUT/overlay.json"

# (4) The CVM's encrypted environment.
{
  printf 'ZKAPI_RPC_URL=%s\nPUBLIC_RPC_URL=%s\n' "$ZKAPI_RPC_URL" "$PUBLIC_RPC_URL"
  cat "$SECRETS/seeds.env" "$SECRETS/operator.env"
  printf 'LUNAR_MANIFEST_B64=%s\n' "$(base64 -w0 < "$OUT/lunar.json")"
  printf 'LUNAR_TRUSTED_B64=%s\n' "$(base64 -w0 < "$OUT/trusted.json")"
} > "$SECRETS/phala.env.tmp"
mv "$SECRETS/phala.env.tmp" "$SECRETS/phala.env"

sender=$(sed -n 's/^ZKAPI_CHALLENGE_SENDER=//p' "$SECRETS/operator.env")
log "vault:     $(jq -r .contract_address "$OUT/lunar.json") (block $(jq -r .deploy_block "$OUT/lunar.json"))"
log "env:       $SECRETS/phala.env"
log "signer:    $sender holds $(cast balance --ether "$sender") ETH; keep at least 0.6 Sepolia ETH there"
