#!/bin/bash
# Prepare on a connected machine with GitHub CLI, GNU tar and dpkg.
set -euo pipefail
if [[ $# != 2 || ! $1 =~ ^[0-9]+\.[0-9]+\.[0-9]+-[0-9]+$ || ! $2 =~ ^[0-9]+\.[0-9]+\.[0-9]+-[0-9]+$ ]]; then
  echo "Usage: $0 INSTALLED_VERSION NEW_VERSION (include the Debian revision)" >&2
  exit 2
fi
dpkg --compare-versions "$2" gt "$1"
repo=Ringmeow/Ringmeow
stage=$(mktemp -d)
trap 'rm -rf -- "$stage"' EXIT
fetch() {
  local version=$1 name=$2 dir="$stage/$2"
  gh release download "v$version" -R "$repo" -D "$dir" -p '*.deb' -p '*.deb.sigstore.json'
  gh attestation verify "$dir/Ringmeow.deb" --bundle "$dir/Ringmeow.deb.sigstore.json" --repo "$repo" \
    --cert-identity "https://github.com/$repo/.github/workflows/unix-installers.yml@refs/heads/main" \
    --source-ref refs/heads/main --deny-self-hosted-runners
  test "$(dpkg-deb -f "$dir/Ringmeow.deb" Version)" = "$version"
  test "$(dpkg-deb -f "$dir/Ringmeow.deb" Package)" = ringmeow
  test "$(dpkg-deb -f "$dir/Ringmeow.deb" Architecture)" = all
  for ext in deb deb.sigstore.json; do mv "$dir/Ringmeow.$ext" "$stage/$name.$ext"; done
}
fetch "$1" previous
fetch "$2" candidate
output="Ringmeow-$1-to-$2.tar"
tar --format=ustar --owner=0 --group=0 --numeric-owner -C "$stage" -cf "$stage/update.tar" candidate.deb candidate.deb.sigstore.json previous.deb previous.deb.sigstore.json
set -C
cat "$stage/update.tar" > "$output"
echo "Created $output"
