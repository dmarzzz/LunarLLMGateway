#!/usr/bin/env bash
# clientd.sh ARGS...: run zkapi-clientd, and the zkapi-walletd it starts, so
# that they trust the gateway's own CA and no public one. Linux only. Give it to
# lunarproxy in place of the binary (lunarproxy config --zkapi-bin), with these
# two in the lunarproxy --env-file:
#   LUNAR_CLIENTD  absolute path of zkapi-clientd
#   SSL_CERT_FILE  absolute path of the gateway's ca.crt
# With a public CA trusted, Phala's gateway could end TLS with its own wildcard
# certificate and read prompts (docs/PHALA.md, "Use it"). Go drops the public
# CAs when SSL_CERT_FILE and SSL_CERT_DIR are both set. The Rust companion does
# not: openssl-probe adds the system directories anyway. So they are hidden, by
# empty mounts that only this process and its children see. No root needed.
# If that is impossible, nothing is started.
set -euo pipefail

die() { echo "[clientd.sh] error: $*" >&2; exit 1; }

[ "$(uname -s)" = Linux ] || die "Linux only: elsewhere the system's public CAs cannot be switched off"
for name in LUNAR_CLIENTD SSL_CERT_FILE; do
  [[ "${!name:-}" = /* ]] || die "$name is not an absolute path"
done
[ -x "$LUNAR_CLIENTD" ] || die "cannot run LUNAR_CLIENTD: $LUNAR_CLIENTD"
[ -s "$SSL_CERT_FILE" ] || die "no CA in SSL_CERT_FILE: $SSL_CERT_FILE"
for tool in unshare setpriv mount; do
  command -v "$tool" >/dev/null || die "needs $tool (util-linux)"
done
export SSL_CERT_DIR=/nonexistent

private=(unshare --user --map-current-user --keep-caps --mount --)
"${private[@]}" mount -t tmpfs -o ro none /etc 2>/dev/null \
  || die "this system refuses private mounts to users (on Ubuntu 24.04: sysctl kernel.apparmor_restrict_unprivileged_userns); use a container without public CAs"

# A new user namespace clears the death signal that lunarproxy sets on its
# children, so ask for it again. Everything below is exec: the pid stays.
drop=(setpriv --inh-caps=-all --ambient-caps=-all)
case "$(cat "/proc/$PPID/comm")" in lunarproxy*) drop+=(--pdeathsig TERM) ;; esac

# The directories are those of openssl-probe for Linux.
# shellcheck disable=SC2016
exec "${private[@]}" bash -euc '
  for dir in /etc/ssl/certs /etc/pki/tls/certs /etc/security/certificates; do
    [ ! -d "$dir" ] || mount -t tmpfs -o ro,size=4k,mode=0755 none "$dir"
  done
  [ -s "$SSL_CERT_FILE" ] || { echo "[clientd.sh] error: move $SSL_CERT_FILE out of the system CA directory" >&2; exit 1; }
  exec "$@"' clientd.sh "${drop[@]}" "$LUNAR_CLIENTD" "$@"
