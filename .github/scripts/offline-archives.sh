#!/bin/bash
# Attach ready-made offline upgrade archives to a release, one for each of
# the most recent earlier stable releases, so "Upgrade from file" works
# without GitHub CLI. Each archive is built and checked by
# installers/linux/offline-archive.sh, which verifies both signed packages.
# Usage: offline-archives.sh TAG [COUNT]   (needs GH_TOKEN and GH_REPO)
set -euo pipefail
tag=$1
count=${2:-10}
[[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+-[0-9]+$ ]] || { echo "Invalid release tag $tag" >&2; exit 2; }
if ! [[ $count =~ ^[0-9]+$ ]] || (( count < 1 || count > 20 )); then
  echo "Invalid count $count" >&2
  exit 2
fi
version=${tag#v}
helper="$(cd "$(dirname "$0")/../.." && pwd)/installers/linux/offline-archive.sh"
existing=$(gh release view "$tag" --json assets --jq '.assets[].name')
mapfile -t earlier < <(
  gh api "repos/$GH_REPO/releases?per_page=100" --jq '.[] | select(.draft == false and .prerelease == false) | .tag_name' |
    grep -E '^v[0-9]+\.[0-9]+\.[0-9]+-[0-9]+$' | sed 's/^v//' |
    while read -r previous; do
      if dpkg --compare-versions "$previous" lt "$version"; then echo "$previous"; fi
    done | sort -V -r | head -n "$count"
)
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
made=0
for previous in "${earlier[@]}"; do
  name="Ringmeow-$previous-to-$version.tar"
  if grep -qxF "$name" <<<"$existing"; then
    echo "$name is already attached"
    continue
  fi
  if ! (cd "$work" && bash "$helper" "$previous" "$version"); then
    echo "::warning::Skipped $name: the $previous release could not be verified"
    rm -f -- "$work/$name"
    continue
  fi
  test "$(tar -tf "$work/$name" | sort | tr '\n' ' ')" = "candidate.deb candidate.deb.sigstore.json previous.deb previous.deb.sigstore.json "
  gh release upload "$tag" "$work/$name"
  rm -f -- "$work/$name"
  made=$((made + 1))
done
echo "Attached $made offline upgrade archives to $tag"
if (( ${#earlier[@]} > 0 )) && ! gh release view "$tag" --json assets --jq '.assets[].name' | grep -q '^Ringmeow-.*-to-'"$version"'\.tar$'; then
  echo "No offline upgrade archive could be attached to $tag" >&2
  exit 1
fi
