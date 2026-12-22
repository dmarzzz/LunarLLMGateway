#!/bin/sh
# sidecar init|onion: the glue of deploy/phala/compose.yml.
#
#   init   one-shot, before everything else and on every boot. Idempotent: it
#          makes keys only when they are missing and rewrites a file only when
#          its content changed. Inside the CVM it makes
#            /onion/hs-{rpc,server,keyd}  onion service keys (onion container)
#            /pki/ca.{key,crt}            a private CA (no other container)
#            /tls/leaf.{key,crt}          the edge's TLS leaf (edge only)
#            /config/                     public files, read by every service:
#              lunar.json     the client manifest with this CVM's public URLs
#              trusted.json   the operator manifest, as given
#              stack.env      chain, vault and URLs for zkapi-run and signer
#              keyd.json      keyd's config, from the compose
#              leaf.crt ca.crt onion-keyd.pub onion-hosts
#   onion  Tor, publishing the edge's rpc, server and keyd listeners
#
# init reads DSTACK_APP_ID, DSTACK_GATEWAY_DOMAIN, LUNAR_ENDPOINTS (tls|onion),
# LUNAR_MANIFEST_B64, LUNAR_TRUSTED_B64 and KEYD_CONFIG. All but
# LUNAR_ENDPOINTS and KEYD_CONFIG are unmeasured: whoever sets them must not be
# able to run code here or in a reader of /config. So they are checked as whole
# strings (grep would accept any matching line), and stack.env is data that its
# readers parse and never source. test.sh covers both.
#
# LUNAR_ENDPOINTS=plain is the deployment outside a confidential VM
# (docs/PLAIN.md): no dstack variables, no onion keys, no attestation, and the
# operator can read prompts. init then reads LUNAR_HOST_RPC, LUNAR_HOST_SERVER
# and LUNAR_HOST_KEYD, the operator's public names, and either
# LUNAR_TLS_CERT_B64 with LUNAR_TLS_KEY_B64, a certificate of a public CA for
# those names with its key, or LUNAR_TLS_IN_FRONT=yes when TLS ends in the
# operator's own proxy in front of the edge.
set -eu
umask 077
# Character ranges in patterns mean ASCII.
export LC_ALL=C

CONFIG=${LUNAR_CONFIG_DIR:-/config}
PKI=${LUNAR_PKI_DIR:-/pki}
TLS=${LUNAR_TLS_DIR:-/tls}
ONION=${LUNAR_ONION_DIR:-/onion}
TMP=${LUNAR_TMP_DIR:-/tmp}

log() { echo "[sidecar] $*"; }
die() { echo "[sidecar] error: $*" >&2; exit 1; }

# put MODE FILE: install stdin as FILE, atomically, only when it changed.
put() {
  put_mode=$1 put_file=$2
  cat > "$put_file.new"
  chmod "$put_mode" "$put_file.new"
  if cmp -s "$put_file.new" "$put_file"; then
    rm -f "$put_file.new"
  else
    mv -f "$put_file.new" "$put_file"
    log "wrote $put_file"
  fi
}

# stack_env: install stdin as stack.env. Every line must be NAME=value with a
# value that is inert in any shell; anything else stops init.
stack_env() {
  cat > "$TMP/stack.env"
  while IFS= read -r line || [ -n "$line" ]; do
    case "$line" in *=*) ;; *) die "stack.env: not NAME=value" ;; esac
    name=${line%%=*} value=${line#*=}
    case "$name" in '' | *[!A-Z_]*) die "stack.env: bad name" ;; esac
    case "$value" in '' | *[!A-Za-z0-9.:/-]*) die "stack.env: bad value for $name" ;; esac
  done < "$TMP/stack.env"
  put 644 "$CONFIG/stack.env" < "$TMP/stack.env"
}

onion_host() {
  [ -s "$ONION/hs-$1/hostname" ] || return 1
  h=$(tr -d '[:space:]' < "$ONION/hs-$1/hostname")
  echo "$h" | grep -Eqx '[a-z2-7]{56}\.onion' || return 1
  echo "$h"
}

# Tor makes a missing onion key while it reads its configuration, so a run
# without network is enough to learn the addresses.
onion_keys() {
  for s in rpc server keyd; do mkdir -p "$ONION/hs-$s"; done
  chmod 700 "$ONION" "$ONION"/hs-*
  if onion_host rpc >/dev/null && onion_host server >/dev/null && onion_host keyd >/dev/null; then
    return 0
  fi
  log "making the onion keys"
  mkdir -p "$TMP/tor-keygen"
  {
    echo "DataDirectory $TMP/tor-keygen"
    echo "DisableNetwork 1"
    echo "SocksPort 0"
    for s in rpc server keyd; do
      echo "HiddenServiceDir $ONION/hs-$s"
      echo "HiddenServicePort 443 127.0.0.1:1"
    done
  } > "$TMP/torrc-keygen"
  tor --defaults-torrc /dev/null -f "$TMP/torrc-keygen" > "$TMP/tor-keygen.log" 2>&1 &
  pid=$!
  n=0
  until onion_host rpc >/dev/null && onion_host server >/dev/null && onion_host keyd >/dev/null; do
    n=$((n + 1))
    if [ "$n" -gt 60 ] || ! kill -0 "$pid" 2>/dev/null; then
      cat "$TMP/tor-keygen.log" >&2
      die "tor made no onion keys"
    fi
    sleep 1
  done
  kill "$pid"
  wait "$pid" 2>/dev/null || true
}

# certs SAN: the CA (made once) and the edge's leaf. The leaf is issued again
# only when the SAN set changed or less than 30 days are left, always on the
# same key: attestation binds that key.
certs() {
  san=$1
  if [ ! -s "$PKI/ca.key" ] || [ ! -s "$PKI/ca.crt" ]; then
    log "making the CA"
    openssl ecparam -name prime256v1 -genkey -noout -out "$PKI/ca.key"
    openssl req -x509 -new -key "$PKI/ca.key" -sha256 -days 3650 \
      -subj "/O=LunarLLMGateway/CN=LunarLLMGateway CVM CA" \
      -addext "basicConstraints=critical,CA:TRUE,pathlen:0" \
      -addext "keyUsage=critical,keyCertSign,cRLSign" \
      -addext "subjectKeyIdentifier=hash" -out "$PKI/ca.crt.tmp"
    mv "$PKI/ca.crt.tmp" "$PKI/ca.crt"
    rm -f "$TLS/leaf.crt"
  fi
  [ -s "$TLS/leaf.key" ] || openssl ecparam -name prime256v1 -genkey -noout -out "$TLS/leaf.key"
  if [ ! -s "$TLS/leaf.crt" ] || [ "$(cat "$TLS/leaf.san" 2>/dev/null || true)" != "$san" ] \
    || ! openssl x509 -checkend 2592000 -noout -in "$TLS/leaf.crt" >/dev/null \
    || ! openssl verify -CAfile "$PKI/ca.crt" "$TLS/leaf.crt" >/dev/null 2>&1; then
    log "issuing the TLS leaf"
    {
      printf '[req]\nprompt = no\ndistinguished_name = dn\n[dn]\nO = LunarLLMGateway\nCN = lunar\n[leaf]\n'
      printf 'basicConstraints = critical, CA:FALSE\nkeyUsage = critical, digitalSignature\n'
      printf 'extendedKeyUsage = serverAuth\nsubjectKeyIdentifier = hash\nauthorityKeyIdentifier = keyid:always\n'
      printf 'subjectAltName = %s\n' "$san"
    } > "$TMP/leaf.cnf"
    openssl req -new -key "$TLS/leaf.key" -config "$TMP/leaf.cnf" -out "$TMP/leaf.csr"
    openssl x509 -req -in "$TMP/leaf.csr" -CA "$PKI/ca.crt" -CAkey "$PKI/ca.key" \
      -set_serial "0x$(openssl rand -hex 16)" -days 825 -sha256 \
      -extfile "$TMP/leaf.cnf" -extensions leaf -out "$TMP/leaf.crt" 2>/dev/null
    openssl verify -CAfile "$PKI/ca.crt" "$TMP/leaf.crt" >/dev/null || die "the new leaf does not verify"
    # The edge sends the CA after the leaf, so a client can fetch it.
    cat "$TMP/leaf.crt" "$PKI/ca.crt" > "$TLS/leaf.crt.tmp"
    mv "$TLS/leaf.crt.tmp" "$TLS/leaf.crt"
    printf '%s\n' "$san" > "$TLS/leaf.san"
  fi
  put 644 "$CONFIG/leaf.crt" < "$TLS/leaf.crt"
  put 644 "$CONFIG/ca.crt" < "$PKI/ca.crt"
}

# own_cert HOST...: install the operator's certificate and key as the edge's.
# Each check stops a start that clients would refuse later: a key of another
# certificate, a name the certificate lacks, an expired certificate, or a chain
# that the public CAs do not complete (a missing intermediate, a private CA).
own_cert() {
  printf '%s' "$LUNAR_TLS_CERT_B64" | base64 -d > "$TMP/own.crt" || die "LUNAR_TLS_CERT_B64 is not base64"
  printf '%s' "$LUNAR_TLS_KEY_B64" | base64 -d > "$TMP/own.key" || die "LUNAR_TLS_KEY_B64 is not base64"
  pub=$(openssl x509 -in "$TMP/own.crt" -noout -pubkey 2>/dev/null) || die "LUNAR_TLS_CERT_B64 is not a PEM certificate"
  [ "$pub" = "$(openssl pkey -in "$TMP/own.key" -pubout 2>/dev/null)" ] \
    || die "LUNAR_TLS_KEY_B64 is not the key of the certificate"
  openssl x509 -in "$TMP/own.crt" -noout -checkend 0 >/dev/null || die "the certificate has expired"
  for host in "$@"; do
    openssl x509 -in "$TMP/own.crt" -noout -checkhost "$host" 2>/dev/null | grep -q ' does match certificate' \
      || die "the certificate does not name $host"
  done
  openssl verify -CAfile "${LUNAR_PUBLIC_CA_FILE:-/etc/ssl/certs/ca-certificates.crt}" \
    -untrusted "$TMP/own.crt" "$TMP/own.crt" >/dev/null 2>&1 \
    || die "no public CA completes the certificate's chain: give the leaf first, then its intermediates"
  mv -f "$TMP/own.key" "$TLS/leaf.key"
  put 600 "$TLS/leaf.crt" < "$TMP/own.crt"
  put 644 "$CONFIG/leaf.crt" < "$TLS/leaf.crt"
}

# The names of a deployment outside a confidential VM, and its certificate.
plain_endpoints() {
  for v in LUNAR_HOST_RPC LUNAR_HOST_SERVER LUNAR_HOST_KEYD; do
    eval "value=\${$v:-}"
    case "$value" in
      '' | *[!a-z0-9.-]* | [.-]* | *[.-] | *..*) die "$v is not a host name in lower case" ;;
      *.*) ;;
      *) die "$v is not a host name in lower case" ;;
    esac
  done
  rpc=$LUNAR_HOST_RPC server=$LUNAR_HOST_SERVER keyd=$LUNAR_HOST_KEYD indexer=$server
  # zkapi-clientd's CONNECT bridge reaches port 443 only and the edge has one
  # port for each origin, so one name cannot serve two of them.
  if [ "$rpc" = "$server" ] || [ "$rpc" = "$keyd" ] || [ "$server" = "$keyd" ]; then
    die "LUNAR_HOST_RPC, LUNAR_HOST_SERVER and LUNAR_HOST_KEYD must be three different names"
  fi
  if [ -n "${LUNAR_TLS_CERT_B64:-}" ] && [ -n "${LUNAR_TLS_KEY_B64:-}" ]; then
    own_cert "$rpc" "$server" "$keyd"
  elif [ -n "${LUNAR_TLS_CERT_B64:-}${LUNAR_TLS_KEY_B64:-}" ]; then
    die "LUNAR_TLS_CERT_B64 and LUNAR_TLS_KEY_B64 come together"
  elif [ "${LUNAR_TLS_IN_FRONT:-}" = yes ]; then
    # The edge speaks TLS only. This CA is for the hop from the operator's
    # proxy to the edge; no client sees it.
    certs "DNS:$rpc,DNS:$server,DNS:$keyd"
  else
    die "no certificate: set LUNAR_TLS_CERT_B64 and LUNAR_TLS_KEY_B64, or LUNAR_TLS_IN_FRONT=yes if TLS ends in your own proxy"
  fi
}

# The names of a dstack CVM, its onion keys and its own CA.
dstack_endpoints() {
  case "$DSTACK_APP_ID" in *[!0-9a-f]*) die "DSTACK_APP_ID is not 40 hex digits" ;; esac
  [ "${#DSTACK_APP_ID}" -eq 40 ] || die "DSTACK_APP_ID is not 40 hex digits"
  case "$DSTACK_GATEWAY_DOMAIN" in *[!a-z0-9.-]* | [.-]* | *[.-]) die "bad DSTACK_GATEWAY_DOMAIN" ;; esac
  onion_keys
  # The "s" after the port asks Phala's gateway for TLS passthrough: TLS ends
  # in the edge, inside this CVM. Without it TLS would end in the gateway.
  tls() { echo "$DSTACK_APP_ID-$1s.$DSTACK_GATEWAY_DOMAIN"; }
  case "$LUNAR_ENDPOINTS" in
    tls) rpc=$(tls 18711) server=$(tls 18712) indexer=$(tls 18713) keyd=$(tls 18714) ;;
    # As scripts/onion-up.sh: the server's origin also serves the indexer's
    # routes, and direct key mode never calls the verifier.
    onion) rpc=$(onion_host rpc) server=$(onion_host server) keyd=$(onion_host keyd) indexer=$server ;;
    *) die "LUNAR_ENDPOINTS is '$LUNAR_ENDPOINTS', want tls or onion" ;;
  esac
  certs "DNS:$(tls 18711),DNS:$(tls 18712),DNS:$(tls 18713),DNS:$(tls 18714),DNS:$(onion_host rpc),DNS:$(onion_host server),DNS:$(onion_host keyd)"
}

init() {
  need="DSTACK_APP_ID DSTACK_GATEWAY_DOMAIN"
  [ "${LUNAR_ENDPOINTS:-}" != plain ] || need=
  for v in $need LUNAR_ENDPOINTS LUNAR_MANIFEST_B64 LUNAR_TRUSTED_B64 KEYD_CONFIG; do
    eval "value=\${$v:-}"
    [ -n "$value" ] || die "missing environment variable $v"
  done
  # Non-root services read /config; its files are public.
  chmod 755 "$CONFIG"
  if [ "$LUNAR_ENDPOINTS" = plain ]; then plain_endpoints; else dstack_endpoints; fi

  printf '%s' "$LUNAR_MANIFEST_B64" | base64 -d > "$TMP/manifest.json" || die "LUNAR_MANIFEST_B64 is not base64"
  printf '%s' "$LUNAR_TRUSTED_B64" | base64 -d > "$TMP/trusted.json" || die "LUNAR_TRUSTED_B64 is not base64"
  jq -e '.deployment_status == "deployed" and .privacy_mode.ephemeral_key_source == "direct"
    and (.contract_address | test("^0x[0-9a-fA-F]{40}$")) and (.native_price_feed_address | test("^0x[0-9a-fA-F]{40}$"))
    and ([.chain_id, .deploy_block, .request_charge_cap, .native_price_feed_decimals, .native_price_max_age_seconds]
      | all(type == "number" and . == floor and . >= 0))' "$TMP/manifest.json" >/dev/null \
    || die "LUNAR_MANIFEST_B64 is not a deployed custom manifest in direct key mode"
  # The images hold the development proof setup, whose keys one party made:
  # whoever kept its secret can forge proofs and take deposits (docs/TRUST.md).
  # Nothing checks the chain on the dstack path: the manifest is the operator's
  # value there too, and only its runbook keeps it on Sepolia
  # (deploy/phala/vault.sh makes no other manifest). The rule is limited to
  # plain mode so that the Phala start-up is unchanged.
  if [ "$LUNAR_ENDPOINTS" = plain ]; then
    jq -e '(.proof_setup.setup_id | type == "string" and . != "" and . != "dev") or .chain_id == 11155111' \
      "$TMP/manifest.json" >/dev/null \
      || die "the manifest names chain $(jq -r .chain_id "$TMP/manifest.json") with the development proof setup (proof_setup.setup_id dev or absent): only Sepolia, chain 11155111, is served with that setup"
  fi
  jq -e --slurpfile m "$TMP/manifest.json" '.trusted_deployment as $t | $m[0] as $m
    | $t.chain_id == $m.chain_id and $t.deployment_id == $m.deployment_id and $t.deploy_block == $m.deploy_block
    and ($t.contract_address | ascii_downcase) == ($m.contract_address | ascii_downcase)' "$TMP/trusted.json" >/dev/null \
    || die "LUNAR_TRUSTED_B64 and LUNAR_MANIFEST_B64 describe different deployments"
  put 644 "$CONFIG/trusted.json" < "$TMP/trusted.json"
  # Wallets pin the manifest's bytes and attest binds their hash: the same
  # inputs must always give the same file.
  jq --arg rpc "https://$rpc" --arg server "https://$server" --arg indexer "https://$indexer" \
    --arg keyd "https://$keyd" '
    .rpc_url = $rpc | .protocol_server_url = $server | .indexer_url = $indexer
    | .privacy_mode.issuer_url = $keyd | .privacy_mode.verifier_url = $server
    | .privacy_mode.openrouter_inference_base = $keyd + "/v1"' "$TMP/manifest.json" > "$TMP/lunar.json"
  put 644 "$CONFIG/lunar.json" < "$TMP/lunar.json"
  {
    jq -r '"CHAIN_ID=\(.chain_id)", "VAULT=\(.contract_address)", "DEPLOY_BLOCK=\(.deploy_block)",
      "PRICE_FEED=\(.native_price_feed_address)", "PRICE_FEED_DECIMALS=\(.native_price_feed_decimals)",
      "PRICE_MAX_AGE=\(.native_price_max_age_seconds)", "REQUEST_CHARGE_CAP=\(.request_charge_cap)"' "$TMP/lunar.json"
    echo "KEYD_HOST=$keyd"
    echo "KEYD_BASE=https://$keyd"
  } | stack_env

  printf '%s' "$KEYD_CONFIG" | jq . > "$TMP/keyd.json" || die "KEYD_CONFIG is not JSON"
  put 644 "$CONFIG/keyd.json" < "$TMP/keyd.json"
  if [ "$LUNAR_ENDPOINTS" != plain ]; then
    put 644 "$CONFIG/onion-keyd.pub" < "$ONION/hs-keyd/hs_ed25519_public_key"
    printf 'rpc %s\nserver %s\nkeyd %s\n' "$(onion_host rpc)" "$(onion_host server)" "$(onion_host keyd)" \
      | put 644 "$CONFIG/onion-hosts"
  fi

  log "ready ($LUNAR_ENDPOINTS endpoints)"
  log "manifest sha256 $(sha256sum < "$CONFIG/lunar.json" | cut -d' ' -f1)"
  log "manifest url    https://$server/config.json"
  if [ "$LUNAR_ENDPOINTS" = plain ]; then
    log "no confidential VM and no attestation: the operator can read prompts"
  else
    sed 's/^/[sidecar] onion /' "$CONFIG/onion-hosts"
  fi
}

onion() {
  : "${EDGE_IP:?}"
  # Port 443 only: zkapi-clientd's CONNECT bridge refuses any other. Tor
  # resolves a target name once, at startup, so the edge has a fixed address.
  mkdir -p "$ONION/tor-data"
  {
    echo "DataDirectory $ONION/tor-data"
    echo "SocksPort 0"
    echo "Log notice stdout"
    echo "Log notice file $TMP/tor.log"
    echo "HiddenServiceDir $ONION/hs-rpc"
    echo "HiddenServicePort 443 $EDGE_IP:18711"
    echo "HiddenServiceDir $ONION/hs-server"
    echo "HiddenServicePort 443 $EDGE_IP:18712"
    echo "HiddenServiceDir $ONION/hs-keyd"
    echo "HiddenServicePort 443 $EDGE_IP:18714"
  } > "$TMP/torrc"
  exec tor --defaults-torrc /dev/null -f "$TMP/torrc"
}

case "${1:-}" in
  init) init ;;
  onion) onion ;;
  *)
    echo "usage: sidecar init|onion" >&2
    exit 2
    ;;
esac
