#!/usr/bin/env bash
# Fetch the tagged build, verify all six images, and reproduce both Compose files.
set -euo pipefail
cd "$(dirname "$0")/../.."
die() { echo "[prepare] $*" >&2; exit 1; }
[ "$#" = 1 ] || die "usage: deploy/phala/prepare.sh TAG"
tag=$1
repo=${LUNAR_REPO:-dmarzzz/LunarLLMGateway}
commit=$(git rev-parse --verify "refs/tags/$tag^{commit}") || die "fetch the release tag first"
if [ "$(git rev-parse HEAD)" != "$commit" ] || ! git diff --quiet HEAD --; then
  die "check out a clean copy of $tag first"
fi
[ -s third_party/zkapi/Cargo.toml ] || die "run git submodule update --init third_party/zkapi"

run=$(gh run list -R "$repo" -w images.yml --commit "$commit" --event push --status success \
  --json databaseId,headBranch | jq -er --arg t "$tag" 'map(select(.headBranch == $t))[0].databaseId') \
  || die "no successful images build for $repo at $tag"
mkdir -p run/phala
tmp=$(mktemp -d run/phala/release.XXXXXX)
trap 'rm -rf "$tmp"' EXIT
gh run download "$run" -R "$repo" -n release -D "$tmp"
deploy/phala/verify-images.sh "$tag" "$tmp/images.env"
deploy/phala/render.sh "$tmp/images.env"
deploy/phala/render.sh --cpu "$tmp/images.env"
for name in compose.yml compose.cpu.yml; do
  cmp "$tmp/run/phala/$name" "run/phala/$name" || die "$name differs from the tagged build"
done
mv "$tmp/images.env" run/phala/images.env
echo "[prepare] verified $repo $tag. Files are in run/phala/."
