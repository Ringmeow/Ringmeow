#!/bin/sh
set -eu

if [ "$#" -ne 3 ]; then
  printf 'Usage: %s VERSION SQLCIPHER_SOURCE OUTPUT_DIRECTORY\n' "$0" >&2
  exit 2
fi
version=$1
sqlcipher_source=$(realpath "$2")
output=$(realpath -m "$3")
project=$(CDPATH='' cd -- "$(dirname -- "$0")/../.." && pwd)
arch=$(dpkg --print-architecture)
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT

: "${SQLCIPHER_PREFIX:?Set SQLCIPHER_PREFIX to the SQLCipher installation directory}"
export CGO_ENABLED=1
export CGO_CFLAGS="-I$SQLCIPHER_PREFIX/include"
export CGO_LDFLAGS="-L$SQLCIPHER_PREFIX/lib -Wl,-rpath,\$ORIGIN"
export LD_LIBRARY_PATH="$SQLCIPHER_PREFIX/lib${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"

install -d "$stage/DEBIAN" "$stage/usr/lib/ringmeow" "$stage/lib/systemd/system" \
  "$stage/etc/ringmeow" "$stage/usr/share/doc/ringmeow/licenses"
cd "$project"
go build -buildvcs=false -tags libsqlite3 -mod=readonly -trimpath -ldflags="-s -w -X=main.appVersion=$version" -o "$stage/usr/lib/ringmeow/ringmeow" .
# The service account must be able to run packages built under umask 077.
chmod 0755 "$stage/usr/lib/ringmeow/ringmeow"
install -m 0644 "$SQLCIPHER_PREFIX/lib/libsqlite3.so.0" "$stage/usr/lib/ringmeow/libsqlite3.so.0"
ln -s libsqlite3.so.0 "$stage/usr/lib/ringmeow/libsqlite3.so"
install -m 0755 installers/linux/open-dashboard installers/linux/firewall.py installers/linux/auto-update.py installers/linux/power-action installers/linux/login-message "$stage/usr/lib/ringmeow/"
# The login message hook is shipped but not switched on: the package is just
# the software, and the setup assistant (install.sh) turns the message on.
install -m 0644 installers/linux/60-ringmeow "$stage/usr/lib/ringmeow/60-ringmeow"
install -m 0644 installers/linux/ringmeow.service installers/linux/ringmeow-update.service installers/linux/ringmeow-update.timer installers/linux/ringmeow-power.path installers/linux/ringmeow-power.service installers/linux/ringmeow-firewall.path installers/linux/ringmeow-firewall.service "$stage/lib/systemd/system/"
install -m 0644 installers/linux/ringmeow.conf "$stage/etc/ringmeow/"
install -Dm0644 installers/linux/ringmeow-dashboard.conf "$stage/etc/fail2ban/filter.d/ringmeow-dashboard.conf"
install -Dm0644 installers/linux/ringmeow.desktop "$stage/usr/share/applications/ringmeow.desktop"
install -Dm0644 installers/linux/ringmeow.metainfo.xml "$stage/usr/share/metainfo/ringmeow.metainfo.xml"
install -Dm0644 admin_assets/ringmeow-icon.svg "$stage/usr/share/icons/hicolor/scalable/apps/ringmeow.svg"
install -m 0755 installers/linux/postinst installers/linux/prerm installers/linux/postrm "$stage/DEBIAN/"
printf '/etc/ringmeow/ringmeow.conf\n' > "$stage/DEBIAN/conffiles"

notices="$stage/usr/share/doc/ringmeow/licenses"
install -m 0644 LICENSE "$notices/ringmeow-gpl-3.0"
# Debian's standard copyright file: Ringmeow's own licence, and where the
# licences of the parts it includes are.
cat > "$stage/usr/share/doc/ringmeow/copyright" <<'COPYRIGHT'
Format: https://www.debian.org/doc/packaging-manuals/copyright-format/1.0/
Upstream-Name: Ringmeow
Upstream-Contact: support@ringmeow.com
Source: https://github.com/Ringmeow/Ringmeow

Files: *
Copyright: Ringmeow.com
License: GPL-3
 On Debian systems the full text is in /usr/share/common-licenses/GPL-3,
 and a copy is in /usr/share/doc/ringmeow/licenses/ringmeow-gpl-3.0.
Comment: The libraries and tools Ringmeow includes keep their own licences,
 which are in /usr/share/doc/ringmeow/licenses/.
COPYRIGHT
chmod 0644 "$stage/usr/share/doc/ringmeow/copyright"
# Verify the pinned upstream archive before packaging the binary and licence.
gh_version=2.107.0
case "$arch" in
  amd64) gh_sha256=3ff57ee1d323cf8ccb836f8fa4e59b9490aec0ebf596478e90f2ddd796bbb270 ;;
  arm64) gh_sha256=2aa49071b5cc4665ae6f3af7d513f874fa9a648daf0aa4107f0630444ffbca1f ;;
  *) printf 'Unsupported architecture for the update verifier: %s\n' "$arch" >&2; exit 1 ;;
esac
gh_directory="gh_${gh_version}_linux_$arch"
gh_archive="$stage/$gh_directory.tar.gz"
curl --proto '=https' --proto-redir '=https' -fsSL --retry 3 --max-time 90 \
  "https://github.com/cli/cli/releases/download/v$gh_version/$gh_directory.tar.gz" -o "$gh_archive"
printf '%s  %s\n' "$gh_sha256" "$gh_archive" | sha256sum -c -
tar -xzf "$gh_archive" -C "$stage" "$gh_directory/bin/gh" "$gh_directory/LICENSE"
install -Dm0755 "$stage/$gh_directory/bin/gh" "$stage/usr/lib/ringmeow/$arch/gh"
"$stage/usr/lib/ringmeow/$arch/gh" attestation trusted-root > "$stage/usr/lib/ringmeow/trusted-root.jsonl"
test -s "$stage/usr/lib/ringmeow/trusted-root.jsonl"
chmod 0644 "$stage/usr/lib/ringmeow/trusted-root.jsonl"
install -m0644 admin_assets/ringmeow-logo.svg "$stage/usr/lib/ringmeow/logo.svg"
install -m 0644 "$stage/$gh_directory/LICENSE" "$notices/github-cli-mit"
rm -rf -- "$gh_archive" "${stage:?}/${gh_directory:?}"

install -m 0644 "$sqlcipher_source/LICENSE.md" "$notices/sqlcipher.md"
install -m 0644 "$(go env GOROOT)/LICENSE" "$notices/go"
go list -buildvcs=false -tags libsqlite3 -mod=readonly -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' . |
  sort -u > "$stage/modules"
while read -r module revision source; do
  [ -n "$module" ] || continue
  label=$(printf '%s@%s' "$module" "$revision" | tr / _)
  for license in "$source"/LICENSE* "$source"/COPYING* "$source"/NOTICE*; do
    [ -f "$license" ] || continue
    install -m 0644 "$license" "$notices/$label-$(basename "$license")"
  done
done < "$stage/modules"
awk 'NF && !seen[$1]++ { print $1, $2 }' "$stage/modules" > "$notices/linked-modules.txt"
rm "$stage/modules"

cat > "$stage/DEBIAN/control" <<CONTROL
Package: ringmeow
Version: $version
Architecture: $arch
Maintainer: Ringmeow <support@ringmeow.com>
Homepage: https://www.ringmeow.com
Depends: adduser, ca-certificates, curl, init-system-helpers, libssl3 | libssl3t64, openssl, python3
Suggests: ufw
Section: net
Priority: optional
Description: WhatsApp calls on your home SIP phone
 Ringmeow rings your SIP home phone, FRITZ!Box or phone app whenever someone
 calls your WhatsApp, and runs a local Dashboard to set it up.
CONTROL
mkdir -p "$output"
dpkg-deb --root-owner-group --build "$stage" "$output/ringmeow_${version}_${arch}.deb"
