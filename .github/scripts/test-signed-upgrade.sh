#!/bin/bash
# Only for clean, disposable GitHub-hosted Debian-compatible runners.
set -euo pipefail
[[ ${GITHUB_ACTIONS:-} == true && ${RUNNER_ENVIRONMENT:-} == github-hosted ]]
if dpkg-query -W whatssip 2>/dev/null; then exit 1; fi
repo=Ringmeow/Ringmeow
arch=$(dpkg --print-architecture)
version=$(dpkg-deb -f dist/Ringmeow.deb Version)
previous=$(gh release view -R "$repo" --json tagName --jq .tagName)
[[ $previous =~ ^v[0-9]+\.[0-9]+\.[0-9]+-[0-9]+$ ]]
dpkg --compare-versions "$version" gt "${previous#v}"
gh release download "$previous" -R "$repo" -p '*.deb' -p '*.deb.sha256' -p '*.deb.sigstore.json' -D previous
# Releases before 0.1.87-1 name the package WhatsSIP.deb.
for ext in deb deb.sha256 deb.sigstore.json; do
  if [[ -e "previous/WhatsSIP.$ext" ]]; then mv "previous/WhatsSIP.$ext" "previous/Ringmeow.$ext"; fi
done
verify() {
  local signer
  for signer in "$@"; do
    if gh attestation verify "$dir/Ringmeow.deb" --repo "$signer" --bundle "$dir/Ringmeow.deb.sigstore.json" \
      --cert-identity "https://github.com/$signer/.github/workflows/unix-installers.yml@refs/heads/main" \
      --source-ref refs/heads/main --deny-self-hosted-runners; then
      return 0
    fi
  done
  return 1
}
for dir in previous dist; do
  (cd "$dir" && echo "$(cat Ringmeow.deb.sha256)  Ringmeow.deb" | sha256sum -c -)
done
# The previous release may predate the move to Ringmeow/Ringmeow; the candidate is always signed here.
dir=previous verify "$repo" WhatsSIP/WhatsSIP JohnWallerUK/WhatsSIP
dir=dist verify "$repo"
unset GH_TOKEN GITHUB_TOKEN
dpkg-deb -x dist/Ringmeow.deb candidate
sudo dpkg -i previous/Ringmeow.deb
sudo systemctl stop whatssip-update.timer
sudo systemctl is-active whatssip
openssl rand -hex 24 > "$RUNNER_TEMP/login"
trap 'rm -f "$RUNNER_TEMP/login"' EXIT
login() {
  python3 - "$1" "$RUNNER_TEMP/login" <<'PY'
import re, sys
from pathlib import Path
from urllib.request import build_opener, HTTPCookieProcessor
from urllib.parse import urlencode
from http.cookiejar import CookieJar
browser = build_opener(HTTPCookieProcessor(CookieJar()))
url = "http://127.0.0.1:8443/login"
token = re.search(rb'name="token" value="([^"]+)"', browser.open(url).read())[1].decode()
pw = Path(sys.argv[2]).read_text().strip()
fields = {"replacement":pw,"confirmation":pw} if sys.argv[1]=="setup" else {"password":pw}
page = browser.open(url, urlencode(dict(fields,token=token)).encode()).read()
assert (b"Admin password created" if sys.argv[1]=="setup" else b"SIP device or PBX IP address") in page
PY
}
login setup
login check
before=$(sudo sha256sum /var/lib/whatssip/secrets/session-key /etc/whatssip/whatssip.conf /var/lib/whatssip-update-settings/schedule.json)
# The previous release predates local uploads. Exercise the candidate updater
# and its trust material against a real installed predecessor.
sudo install -d -m700 /var/lib/whatssip-updater
sudo install -m644 candidate/usr/lib/whatssip/trusted-root.jsonl /usr/lib/whatssip/
sudo install -m755 "candidate/usr/lib/whatssip/$arch/gh" "/usr/lib/whatssip/$arch/gh"
stage=/var/lib/whatssip-update-settings/local-update
sudo install -d -m700 -o whatssip "$stage"
for ext in deb deb.sigstore.json; do
  sudo install -o whatssip -m600 "previous/Ringmeow.$ext" "$stage/previous.$ext"
  sudo install -o whatssip -m600 "dist/Ringmeow.$ext" "$stage/candidate.$ext"
done
sudo systemd-run --wait --pipe -p IPAddressDeny=any -p IPAddressAllow=localhost \
  python3 -I "$PWD/candidate/usr/lib/whatssip/auto-update.py"
test "$(dpkg-query -W -f='${Version}' whatssip)" = "$version"
sudo test ! -e "$stage"
sudo systemctl is-active whatssip
test "$before" = "$(sudo sha256sum /var/lib/whatssip/secrets/session-key /etc/whatssip/whatssip.conf /var/lib/whatssip-update-settings/schedule.json)"
login check
