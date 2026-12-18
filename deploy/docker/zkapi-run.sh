#!/bin/sh
# zkapi-run indexer|db-init|challenger|server: the zkAPI operator services in
# their containers, with the command lines of scripts/stack-up.sh. Deployment
# facts (chain, vault, deploy block, caps) come from /config/stack.env, which
# the init sidecar derives from the manifest. Secrets come from the environment
# and stay there. The one exception is the RPC URL, which zkapi-indexerd takes
# only as a flag.
set -eu

CONFIG=${LUNAR_CONFIG_DIR:-/config}
DATA=${LUNAR_DATA_DIR:-/data}

die() { echo "zkapi-run: $*" >&2; exit 1; }
need() {
  for name in "$@"; do
    eval "value=\${$name:-}"
    [ -n "$value" ] || die "missing environment variable $name"
  done
}

# One checkpoint per signer account. zkapi-challenged refuses the checkpoint of
# another sender, so after a change of ZKAPI_CHALLENGE_SENDER the old one is
# kept as challenges.json.<sender> and the challenger scans again from the
# deploy block. It holds the nonces that the old account has reserved, so it
# comes back with that account. A checkpoint that differs in anything else, or
# cannot be read, stays where it is and the challenger refuses it.
select_checkpoint() {
  checkpoint=$DATA/challenges.json
  sender=$(printf '%s' "$ZKAPI_CHALLENGE_SENDER" | tr 'A-F' 'a-f')
  printf '%s' "$sender" | tr '\n' '?' | grep -Eqx '0x[0-9a-f]{40}' \
    || die "ZKAPI_CHALLENGE_SENDER is not an address"
  if [ -f "$checkpoint" ]; then
    # Its first four fields: "SENDER CHAIN_ID VAULT FROM_BLOCK".
    owner=$(tr -d ' \t\r\n' < "$checkpoint" | sed -n 's/^{"sender":"\(0x[0-9a-f]\{40\}\)","chain_id":\([0-9]*\),"contract_address":"0x0*\([0-9a-f]*\)","from_block":\([0-9]*\),.*/\1 \2 \3 \4/p')
    vault=$(printf '%s\n' "$VAULT" | tr 'A-F' 'a-f' | sed 's/^0x0*//')
    if [ "${owner#* }" = "$CHAIN_ID $vault $DEPLOY_BLOCK" ] && [ "${owner%% *}" != "$sender" ]; then
      echo "zkapi-run: the signer account changed from ${owner%% *} to $sender"
      mv "$checkpoint" "$checkpoint.${owner%% *}"
    fi
  fi
  if [ ! -e "$checkpoint" ] && [ -f "$checkpoint.$sender" ]; then
    echo "zkapi-run: using the earlier checkpoint of $sender"
    mv "$checkpoint.$sender" "$checkpoint"
  fi
}

[ -s "$CONFIG/stack.env" ] || die "missing $CONFIG/stack.env (did init succeed?)"
# Parsed, never sourced: its values derive from unmeasured input, and this
# container holds the seeds.
while IFS='=' read -r name value; do
  case "$name" in
    CHAIN_ID) CHAIN_ID=$value ;;
    VAULT) VAULT=$value ;;
    DEPLOY_BLOCK) DEPLOY_BLOCK=$value ;;
    PRICE_FEED) PRICE_FEED=$value ;;
    PRICE_FEED_DECIMALS) PRICE_FEED_DECIMALS=$value ;;
    PRICE_MAX_AGE) PRICE_MAX_AGE=$value ;;
    REQUEST_CHARGE_CAP) REQUEST_CHARGE_CAP=$value ;;
    KEYD_BASE) KEYD_BASE=$value ;;
  esac
done < "$CONFIG/stack.env"
need CHAIN_ID VAULT DEPLOY_BLOCK PRICE_FEED REQUEST_CHARGE_CAP ZKAPI_PROOF_SETUP_DIR \
  LEASE_TTL SETTLEMENT_GRACE SETTLEMENT_DEADLINE

case "${1:-}" in
  indexer)
    need ZKAPI_RPC_URL
    exec zkapi-indexerd --listen 0.0.0.0:18721 --rpc-url "$ZKAPI_RPC_URL" \
      --contract-address "$VAULT" --from-block "$DEPLOY_BLOCK" --chain-id "$CHAIN_ID" \
      --confirmations "${INDEXER_CONFIRMATIONS:-12}" --max-head-age-secs "${INDEXER_MAX_HEAD_AGE:-180}" \
      --cursor-path "$DATA/indexer.cursor"
    ;;
  db-init)
    # Idempotent for the same deployment; refuses a database bound to another.
    # After a crash dockerd starts serverd before compose runs this again, and
    # serverd holds the writer lock. init_database compares the recorded
    # binding before it takes that lock, so a held lock means a database that
    # is in use and not another deployment's: nothing to do. Failing here would
    # keep the challenger down.
    status=0
    out=$(zkapi --proof-setup-dir "$ZKAPI_PROOF_SETUP_DIR" \
      db init --deployment "$CONFIG/trusted.json" --db "$DATA/server.db" 2>&1) || status=$?
    printf '%s\n' "$out"
    if [ "$status" -ne 0 ]; then
      case "$out" in
        *"cannot acquire exclusive server database writer lock"*)
          echo "zkapi-run: $DATA/server.db is in use by a running server; left as it is"
          status=0
          ;;
      esac
    fi
    exit "$status"
    ;;
  challenger)
    need ZKAPI_CHALLENGE_SENDER ZKAPI_CHALLENGE_MAX_FEE_PER_GAS_WEI \
      ZKAPI_CHALLENGE_MAX_PRIORITY_FEE_PER_GAS_WEI ZKAPI_CHALLENGE_PRIORITY_FEE_PER_GAS_WEI
    select_checkpoint
    exec zkapi-challenged --rpc-url http://signer:18724 \
      --indexer-url http://indexer:18721 --sender "$ZKAPI_CHALLENGE_SENDER" \
      --deployment "$CONFIG/trusted.json" \
      --settlement-window-seconds "$((LEASE_TTL + SETTLEMENT_GRACE + SETTLEMENT_DEADLINE))" \
      --chain-id "$CHAIN_ID" --contract-address "$VAULT" --from-block "$DEPLOY_BLOCK" \
      --confirmations "${CHALLENGER_CONFIRMATIONS:-2}" --db-path "$DATA/server.db" \
      --checkpoint "$DATA/challenges.json" --proof-setup-dir "$ZKAPI_PROOF_SETUP_DIR" \
      --max-fee-per-gas-wei "$ZKAPI_CHALLENGE_MAX_FEE_PER_GAS_WEI" \
      --max-priority-fee-per-gas-wei "$ZKAPI_CHALLENGE_MAX_PRIORITY_FEE_PER_GAS_WEI" \
      --priority-fee-per-gas-wei "$ZKAPI_CHALLENGE_PRIORITY_FEE_PER_GAS_WEI" \
      --status-listen 127.0.0.1:18725
    ;;
  server)
    need ZKAPI_RPC_URL ZKAPI_STATE_SEED ZKAPI_CLEAR_SEED ZKAPI_OPENROUTER_MANAGEMENT_KEY KEYD_BASE
    # serverd hands KEYD_BASE/v1 to every client as the lease's inference base,
    # so it must be keyd's public https origin. The shim carries serverd's own
    # calls to that name straight to the edge; everything else (the chain RPC,
    # the indexer) bypasses the shim, which would refuse it. ca-bundle.crt is
    # the public roots plus the CVM's own CA.
    rpc_host=${ZKAPI_RPC_URL#*://}
    rpc_host=${rpc_host%%[/?#]*}
    rpc_host=${rpc_host##*@}
    rpc_host=${rpc_host%%:*}
    export HTTPS_PROXY=http://shim:18757 NO_PROXY="$rpc_host,indexer,localhost,127.0.0.1"
    export SSL_CERT_FILE="$CONFIG/ca-bundle.crt"
    # The RPC URL may carry a provider key: passed in the environment.
    export ZKAPI_NATIVE_BILLING_RPC_URL="$ZKAPI_RPC_URL"
    unset ZKAPI_RPC_URL https_proxy no_proxy || true
    exec zkapi --protocol-version 2 --chain-id "$CHAIN_ID" --contract-address "$VAULT" \
      --request-charge-cap "$REQUEST_CHARGE_CAP" --proof-setup-dir "$ZKAPI_PROOF_SETUP_DIR" \
      serverd --listen 0.0.0.0:18720 --indexer-url http://indexer:18721 \
      --native-price-feed-address "$PRICE_FEED" --native-price-feed-decimals "$PRICE_FEED_DECIMALS" \
      --native-price-max-age-seconds "$PRICE_MAX_AGE" \
      --openrouter-lease-ttl-seconds "$LEASE_TTL" --openrouter-settlement-grace-seconds "$SETTLEMENT_GRACE" \
      --openrouter-settlement-deadline-seconds "$SETTLEMENT_DEADLINE" \
      --deployment "$CONFIG/trusted.json" --db-path "$DATA/server.db" \
      --openrouter-api-base "$KEYD_BASE"
    ;;
  *)
    echo "usage: zkapi-run indexer|db-init|challenger|server" >&2
    exit 2
    ;;
esac
