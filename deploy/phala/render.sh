#!/usr/bin/env bash
# render.sh [--cpu] IMAGES_ENV: write run/phala/compose.yml, the compose file
# to deploy, from deploy/phala/compose.yml and the digests of one release.
#   IMAGES_ENV  images.env of the release workflow (.github/workflows/images.yml):
#               one NAME=sha256:<64 hex> line for each of SIDECAR, ZKAPI,
#               SIGNER, KEYD, ATTEST and EDGE
#   --cpu       leave the vllm service out (a rehearsal on a CPU CVM); the
#               output is run/phala/compose.cpu.yml
# Deterministic: the same template and digests give the same bytes, so anyone
# can repeat it and compare the result with the compose inside an attestation.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
die() { echo "[render] error: $*" >&2; exit 1; }
usage() { echo "usage: render.sh [--cpu] IMAGES_ENV" >&2; exit 2; }

cpu=0
[ "${1:-}" != --cpu ] || { cpu=1; shift; }
[ "$#" = 1 ] || usage
images=$1
[ -f "$images" ] || die "no such file: $images"
template=$ROOT/deploy/phala/compose.yml
out=$ROOT/run/phala/compose.yml
[ "$cpu" = 0 ] || out=$ROOT/run/phala/compose.cpu.yml
mkdir -p "$ROOT/run/phala"

repo=${LUNAR_REPO:-dmarzzz/LunarLLMGateway}
[[ $repo =~ ^[a-zA-Z0-9-]+/[a-zA-Z0-9_.-]+$ ]] || die "expected LUNAR_REPO=owner/repository"
owner=$(tr '[:upper:]' '[:lower:]' <<<"${repo%%/*}")
rules=(-e "s/__OWNER__/$owner/g")
for name in SIDECAR ZKAPI SIGNER KEYD ATTEST EDGE; do
  digest=$(sed -n "s/^$name=sha256:\([0-9a-f]\{64\}\)\$/\1/p" "$images")
  [ "${#digest}" = 64 ] || die "$images has no single $name=sha256:<64 hex> line"
  rules+=(-e "s/__${name}_DIGEST__/$digest/g")
done
if [ "$cpu" = 1 ]; then
  rules+=(-e '/^  # >>> gpu/,/^  # <<< gpu/d' -e 's|18722/readyz|18722/healthz|')
fi
text=$(sed "${rules[@]}" "$template")
if [ "$cpu" = 1 ] && grep -q '^  vllm:' <<<"$text"; then die "the gpu markers in the template moved"; fi
! grep -n '__[A-Z_]*__' <<<"$text" || die "unrendered placeholder"
unpinned=$(grep -E '^ +image:' <<<"$text" | grep -vE '@sha256:[0-9a-f]{64}$' || true)
[ -z "$unpinned" ] || die "image without a digest: $unpinned"
printf '%s\n' "$text" > "$out.new"
if docker compose version >/dev/null 2>&1; then
  docker compose -f "$out.new" config -q 2>/dev/null || { docker compose -f "$out.new" config -q; die "docker compose rejects $out"; }
fi
mv "$out.new" "$out"
echo "[render] wrote ${out#"$ROOT"/} (sha256 $(shasum -a 256 "$out" | cut -d' ' -f1))"
