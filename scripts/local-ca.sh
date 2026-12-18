#!/usr/bin/env bash
# local-ca.sh [onion-name]: a local CA and one TLS leaf for the prototype's
# https endpoints (DESIGN.md, TLS). Runs on orbital-one, state in run/ca/:
#   ca.key ca.crt     EC P-256 CA, self-signed, 10 years (made once, kept)
#   leaf.key leaf.crt leaf for IP:127.0.0.1, DNS:localhost and DNS:<onion-name>
#   leaf.san          the SAN list the current leaf was issued for
# Idempotent: the leaf is re-issued only when it is missing or the SAN set
# changed. Without an argument the onion name of the current leaf is kept, so
# scripts/chain-up.sh never drops one a later step added. Only the client process trusts ca.crt (SSL_CERT_FILE or the like).
set -euo pipefail
umask 077

ROOT=$(cd "$(dirname "$0")/.." && pwd)
RUN=$ROOT/run/ca
TEMPLATE=$ROOT/deploy/local/leaf.cnf

if [ "$#" -gt 1 ]; then
  echo "usage: local-ca.sh [onion-name]" >&2
  exit 2
fi
onion=${1:-}
if [ -n "$onion" ] && ! [[ "$onion" =~ ^[a-z2-7]{56}\.onion$ ]]; then
  echo "local-ca.sh: '$onion' is not a v3 onion name" >&2
  exit 2
fi
command -v openssl >/dev/null 2>&1 || { echo "missing on PATH: openssl" >&2; exit 1; }
mkdir -p "$RUN"
chmod 700 "$RUN"

log() { echo "[local-ca] $*"; }

if [ ! -s "$RUN/ca.key" ] || [ ! -s "$RUN/ca.crt" ]; then
  log "creating CA"
  rm -f "$RUN/ca.key" "$RUN/ca.crt" "$RUN/leaf.key" "$RUN/leaf.crt" "$RUN/leaf.san"
  openssl ecparam -name prime256v1 -genkey -noout -out "$RUN/ca.key.tmp"
  mv "$RUN/ca.key.tmp" "$RUN/ca.key"
  openssl req -x509 -new -key "$RUN/ca.key" -sha256 -days 3650 \
    -subj "/O=LunarLLMGateway local/CN=LunarLLMGateway local CA" \
    -addext "basicConstraints=critical,CA:TRUE,pathlen:0" \
    -addext "keyUsage=critical,keyCertSign,cRLSign" \
    -addext "subjectKeyIdentifier=hash" \
    -out "$RUN/ca.crt.tmp"
  mv "$RUN/ca.crt.tmp" "$RUN/ca.crt"
fi

san="IP:127.0.0.1,DNS:localhost"
if [ -z "$onion" ] && [ -f "$RUN/leaf.san" ]; then
  onion=$(tr ',' '\n' < "$RUN/leaf.san" | sed -n 's/^DNS:\([a-z2-7]\{56\}\.onion\)$/\1/p' | head -n 1)
fi
if [ -n "$onion" ]; then
  san="$san,DNS:$onion"
fi

if [ ! -s "$RUN/leaf.key" ] || [ ! -s "$RUN/leaf.crt" ] || [ ! -f "$RUN/leaf.san" ] \
  || [ "$(cat "$RUN/leaf.san")" != "$san" ] \
  || ! openssl verify -CAfile "$RUN/ca.crt" "$RUN/leaf.crt" >/dev/null 2>&1; then
  log "issuing leaf for $san"
  tmp=$(mktemp -d "$RUN/.leaf.XXXXXX")
  trap 'rm -rf "$tmp"' EXIT
  sed "s|__SAN__|$san|" "$TEMPLATE" > "$tmp/leaf.cnf"
  openssl ecparam -name prime256v1 -genkey -noout -out "$tmp/leaf.key"
  openssl req -new -key "$tmp/leaf.key" -config "$tmp/leaf.cnf" -out "$tmp/leaf.csr"
  openssl x509 -req -in "$tmp/leaf.csr" -CA "$RUN/ca.crt" -CAkey "$RUN/ca.key" \
    -set_serial "0x$(openssl rand -hex 16)" -days 825 -sha256 \
    -extfile "$tmp/leaf.cnf" -extensions leaf_ext -out "$tmp/leaf.crt" 2>/dev/null
  mv "$tmp/leaf.key" "$RUN/leaf.key"
  mv "$tmp/leaf.crt" "$RUN/leaf.crt"
  printf '%s\n' "$san" > "$RUN/leaf.san"
  rm -rf "$tmp"
  trap - EXIT
fi

openssl verify -CAfile "$RUN/ca.crt" "$RUN/leaf.crt" >/dev/null
chmod 600 "$RUN"/*.key
chmod 644 "$RUN/ca.crt" "$RUN/leaf.crt"
log "ok: $RUN/leaf.crt ($(cat "$RUN/leaf.san")) signed by $RUN/ca.crt"
