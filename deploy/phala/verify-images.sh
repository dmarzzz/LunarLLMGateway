#!/usr/bin/env bash
# verify-images.sh TAG IMAGES_ENV: check that every image digest of a release
# was built by this repository's release workflow from the source at TAG, the
# one checked out here. Needs gh, logged in to any GitHub account.
#   IMAGES_ENV  the published images.env (see render.sh)
# An attestation inside the CVM proves which digests run. Only this check says
# where they came from; docs/PHALA.md, "What a user has to trust", has the rest.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
REPO=${LUNAR_REPO:-dmarzzz/LunarLLMGateway}
owner=$(tr '[:upper:]' '[:lower:]' <<<"${REPO%%/*}")
die() { echo "[verify-images] error: $*" >&2; exit 1; }

[ "$#" = 2 ] || { echo "usage: verify-images.sh TAG IMAGES_ENV" >&2; exit 2; }
tag=$1
images=$2
[ -f "$images" ] || die "no such file: $images"
command -v gh >/dev/null || die "needs the gh CLI"
commit=$(git -C "$ROOT" rev-parse --verify --quiet "refs/tags/$tag^{commit}") || die "no tag $tag here"
[ "$(git -C "$ROOT" rev-parse HEAD)" = "$commit" ] || die "check out $tag first: the source you read must be the one attested"

for name in SIDECAR ZKAPI SIGNER KEYD ATTEST EDGE; do
  digest=$(sed -n "s/^$name=sha256:\([0-9a-f]\{64\}\)\$/\1/p" "$images")
  [ "${#digest}" = 64 ] || die "$images has no single $name=sha256:<64 hex> line"
  image=ghcr.io/$owner/lunar-$(tr '[:upper:]' '[:lower:]' <<<"$name")
  names=$(gh attestation verify "oci://$image@sha256:$digest" --repo "$REPO" \
    --signer-workflow "$REPO/.github/workflows/images.yml" --signer-digest "$commit" \
    --source-ref "refs/tags/$tag" --source-digest "$commit" --deny-self-hosted-runners \
    --format json --jq '.[].verificationResult.statement.subject[].name') \
    || die "$image@sha256:$digest has no valid attestation for $tag ($commit)"
  grep -qxF "$image" <<<"$names" || die "sha256:$digest was attested as $names, not as $image"
  echo "[verify-images] ok $image@sha256:$digest"
done
echo "[verify-images] all 6 images were built from $tag ($commit)"
