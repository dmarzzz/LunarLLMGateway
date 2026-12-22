#!/usr/bin/env bash
# render.sh [--cpu|--plain] IMAGES_ENV: write run/phala/compose.yml, the compose
# file to deploy, from deploy/phala/compose.yml and the digests of one release.
#   IMAGES_ENV  images.env of the release workflow (.github/workflows/images.yml):
#               one NAME=sha256:<64 hex> line for each of SIDECAR, ZKAPI,
#               SIGNER, KEYD, ATTEST and EDGE
#   --cpu       leave the vllm service out (a rehearsal on a CPU CVM); the
#               output is run/phala/compose.cpu.yml
#   --plain     the deployment outside a confidential VM (docs/PLAIN.md): no
#               dstack variables, no attest, onion or vllm service; hostnames,
#               certificate and upstream come from the operator. There is no
#               attestation there, and the operator can read prompts. The
#               output is run/phala/compose.plain.yml
# Deterministic: the same template and digests give the same bytes, so anyone
# can repeat it and compare the result with the compose inside an attestation.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
die() { echo "[render] error: $*" >&2; exit 1; }
usage() { echo "usage: render.sh [--cpu|--plain] IMAGES_ENV" >&2; exit 2; }

cpu=0 plain=0
case "${1:-}" in
  --cpu) cpu=1; shift ;;
  --plain) plain=1; shift ;;
esac
[ "$#" = 1 ] || usage
images=$1
[ -f "$images" ] || die "no such file: $images"
template=$ROOT/deploy/phala/compose.yml
out=$ROOT/run/phala/compose.yml
[ "$cpu" = 0 ] || out=$ROOT/run/phala/compose.cpu.yml
[ "$plain" = 0 ] || out=$ROOT/run/phala/compose.plain.yml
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
# Two kinds of line exist only in the template. A block between "# >>> dstack"
# and "# <<< dstack" needs a dstack CVM: the Phala files keep its text and lose
# the two marker lines, and --plain drops the block. A line that starts with
# "#plain " belongs to the plain render alone, which takes the prefix off; the
# Phala files lose the line. So neither kind changes a byte that Phala measures.
if [ "$plain" = 1 ]; then
  rules+=(-e '/^  # >>> gpu/,/^  # <<< gpu/d' -e '/^ *# >>> dstack$/,/^ *# <<< dstack$/d'
    -e 's/^\( *\)#plain \{0,1\}/\1/')
else
  rules+=(-e '/^ *# >>> dstack$/d' -e '/^ *# <<< dstack$/d' -e '/^ *#plain/d')
fi
text=$(sed "${rules[@]}" "$template")
if [ "$cpu$plain" != 00 ] && grep -q '^  vllm:' <<<"$text"; then die "the gpu markers in the template moved"; fi
if [ "$plain" = 1 ]; then
  ! grep -nE 'dstack|DSTACK|^  attest:|command: \["onion"\]|#plain' <<<"$text" || die "the dstack markers in the template moved"
  grep -q '^      - --attest=none$' <<<"$text" || die "the plain render has no --attest=none"
else
  ! grep -nE '(>>>|<<<) dstack|#plain|LUNAR_ENDPOINTS: plain' <<<"$text" || die "a line of the plain render is left"
fi
! grep -n '__[A-Z_]*__' <<<"$text" || die "unrendered placeholder"
unpinned=$(grep -E '^ +image:' <<<"$text" | grep -vE '@sha256:[0-9a-f]{64}$' || true)
[ -z "$unpinned" ] || die "image without a digest: $unpinned"
printf '%s\n' "$text" > "$out.new"
if docker compose version >/dev/null 2>&1; then
  docker compose -f "$out.new" config -q 2>/dev/null || { docker compose -f "$out.new" config -q; die "docker compose rejects $out"; }
fi
mv "$out.new" "$out"
echo "[render] wrote ${out#"$ROOT"/} (sha256 $(shasum -a 256 "$out" | cut -d' ' -f1))"
