#!/bin/bash
# Only for clean, disposable GitHub-hosted Debian-compatible runners.
set -euo pipefail
[[ ${GITHUB_ACTIONS:-} == true && ${RUNNER_ENVIRONMENT:-} == github-hosted ]]
if dpkg-query -W ringmeow 2>/dev/null; then exit 1; fi
repo=Ringmeow/Ringmeow
version=$(dpkg-deb -f dist/Ringmeow.deb Version)
previous=$(gh release view -R "$repo" --json tagName --jq .tagName)
[[ $previous =~ ^v[0-9]+\.[0-9]+\.[0-9]+-[0-9]+$ ]]
dpkg --compare-versions "$version" gt "${previous#v}"
gh release download "$previous" -R "$repo" -p '*.deb' -p '*.deb.sha256' -p '*.deb.sigstore.json' -D previous
verify() {
  gh attestation verify "$dir/Ringmeow.deb" --repo "$repo" --bundle "$dir/Ringmeow.deb.sigstore.json" \
    --cert-identity "https://github.com/$repo/.github/workflows/unix-installers.yml@refs/heads/main" \
    --source-ref refs/heads/main --deny-self-hosted-runners
}
for dir in previous dist; do
  (cd "$dir" && echo "$(cat Ringmeow.deb.sha256)  Ringmeow.deb" | sha256sum -c -)
done
dir=previous verify
dir=dist verify
unset GH_TOKEN GITHUB_TOKEN
test "$(dpkg-deb -f previous/Ringmeow.deb Package)" = ringmeow
test "$(dpkg-deb -f dist/Ringmeow.deb Package)" = ringmeow
sudo dpkg -i previous/Ringmeow.deb
sudo systemctl stop ringmeow-update.timer
sudo systemctl is-active ringmeow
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

# What must survive every upgrade and every rollback unchanged.
fingerprint() { sudo sha256sum /var/lib/ringmeow/secrets/session-key /var/lib/ringmeow-update-settings/schedule.json | cut -d' ' -f1; }
settings() { sudo cat /etc/ringmeow/ringmeow.conf; }
before=$(fingerprint)
before_settings=$(settings)
account="$(id -u ringmeow):$(id -g ringmeow)"
jail=/etc/fail2ban/jail.d/ringmeow-dashboard.local
sudo install -d /etc/fail2ban/jail.d
sudo install -d -m700 /var/lib/ringmeow-updater
# one-time move: begin
# Leftovers Setup wrote under the product's earlier name.
printf '# Managed by WhatsSIP Setup\n[ringmeow-dashboard]\nenabled = false\n' | sudo tee "$jail" >/dev/null
printf '// Managed by WhatsSIP Setup\nUnattended-Upgrade::Automatic-Reboot "true";\nUnattended-Upgrade::Automatic-Reboot-Time "04:00";\nUnattended-Upgrade::Automatic-Reboot-WithUsers "true";\n' |
  sudo tee /etc/apt/apt.conf.d/99whatssip-reboot >/dev/null
printf 'APT::Periodic::AutocleanInterval "7";\n' | sudo tee /etc/apt/apt.conf.d/52whatssip-os-maintenance >/dev/null
sudo install -d /etc/fail2ban/filter.d
echo old | sudo tee /etc/fail2ban/filter.d/whatssip-dashboard.conf >/dev/null
earlier_left() { sudo find /etc /var /usr /opt -xdev -iname '*whatssip*' -print | grep .; }
# one-time move: end

# The installed (previous) version's updater performs the upgrade, as it does
# on a real machine after Upgrade from file.
upgrade_from_file() {
  local stage=/var/lib/ringmeow-update-settings/local-update
  sudo install -d -m700 -o ringmeow "$stage"
  for ext in deb deb.sigstore.json; do
    sudo install -o ringmeow -m600 "previous/Ringmeow.$ext" "$stage/previous.$ext"
    sudo install -o ringmeow -m600 "dist/Ringmeow.$ext" "$stage/candidate.$ext"
  done
  sudo systemd-run --wait --pipe -p IPAddressDeny=any -p IPAddressAllow=localhost \
    python3 -I /usr/lib/ringmeow/auto-update.py
}
unchanged() {
  sudo systemctl is-active ringmeow
  test "$(id -u ringmeow):$(id -g ringmeow)" = "$account"
  test "$before" = "$(fingerprint)"
  test "$before_settings" = "$(settings)"
  sudo test -f "$jail"
  sudo test ! -e /var/lib/ringmeow-update-settings/local-update
  login check
}

# 1. The new version cannot start: the previous one is put back. Only the
# new version is stopped from starting, so the rollback can succeed.
printf '#!/bin/sh\ntest "$(dpkg-query -W -f=%s ringmeow)" != %s\n' "'\${Version}'" "$version" |
  sudo tee /usr/local/sbin/ringmeow-test-failure >/dev/null
sudo chmod 0755 /usr/local/sbin/ringmeow-test-failure
sudo install -d /etc/systemd/system/ringmeow.service.d
printf '[Service]\nExecStartPre=/usr/local/sbin/ringmeow-test-failure\n' | sudo tee /etc/systemd/system/ringmeow.service.d/test-failure.conf >/dev/null
sudo systemctl daemon-reload
if upgrade_from_file; then exit 1; fi
test "$(dpkg-query -W -f='${db:Status-Abbrev}|${Version}' ringmeow)" = "ii |${previous#v}"
unchanged
sudo rm -r /etc/systemd/system/ringmeow.service.d
sudo systemctl daemon-reload

# 2. The upgrade succeeds.
upgrade_from_file
test "$(dpkg-query -W -f='${db:Status-Abbrev}|${Version}' ringmeow)" = "ii |$version"
unchanged
sudo grep -qx '# Managed by Ringmeow Setup' "$jail"
# one-time move: begin
if earlier_left; then exit 1; fi
sudo grep -qx 'Unattended-Upgrade::Automatic-Reboot "true";' /etc/apt/apt.conf.d/99ringmeow-reboot
# one-time move: end
