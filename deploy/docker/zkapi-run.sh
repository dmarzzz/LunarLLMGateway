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

[ -s "$CONFIG/stack.env" ] || die "missing $CONFIG/stack.env (did init succeed?)"
# shellcheck source=/dev/null
. "$CONFIG/stack.env"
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
    exec zkapi --proof-setup-dir "$ZKAPI_PROOF_SETUP_DIR" \
      db init --deployment "$CONFIG/trusted.json" --db "$DATA/server.db"
    ;;
  challenger)
    need ZKAPI_CHALLENGE_SENDER ZKAPI_CHALLENGE_MAX_FEE_PER_GAS_WEI \
      ZKAPI_CHALLENGE_MAX_PRIORITY_FEE_PER_GAS_WEI ZKAPI_CHALLENGE_PRIORITY_FEE_PER_GAS_WEI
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
