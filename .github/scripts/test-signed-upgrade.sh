#!/bin/bash
# Only for clean, disposable GitHub-hosted Debian-compatible runners.
set -euo pipefail
[[ ${GITHUB_ACTIONS:-} == true && ${RUNNER_ENVIRONMENT:-} == github-hosted ]]
for name in whatssip ringmeow; do
  if dpkg-query -W "$name" 2>/dev/null; then exit 1; fi
done
repo=Ringmeow/Ringmeow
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
old=$(dpkg-deb -f previous/Ringmeow.deb Package)
new=$(dpkg-deb -f dist/Ringmeow.deb Package)
[[ $new == ringmeow && ( $old == whatssip || $old == ringmeow ) ]]
sudo dpkg -i previous/Ringmeow.deb
sudo systemctl stop "$old-update.timer"
sudo systemctl is-active "$old"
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
fingerprint() { sudo sha256sum "/var/lib/$1/secrets/session-key" "/var/lib/$1-update-settings/schedule.json" | cut -d' ' -f1; }
settings() { sudo sed 's/^WHATSSIP_/RINGMEOW_/' "/etc/$1/$1.conf"; }
before=$(fingerprint "$old")
before_settings=$(settings "$old")
account="$(id -u "$old"):$(id -g "$old")"
sudo install -d /etc/fail2ban/jail.d
printf '# Managed by WhatsSIP Setup\n[%s-dashboard]\nenabled = false\n' "$old" | sudo tee "/etc/fail2ban/jail.d/$old-dashboard.local" >/dev/null
sudo install -d -m700 "/var/lib/$old-updater"

# The installed (previous) version's updater performs the upgrade, as it does
# on a real machine after Upgrade from file.
upgrade_from_file() {
  local stage=/var/lib/$old-update-settings/local-update
  sudo install -d -m700 -o "$old" "$stage"
  for ext in deb deb.sigstore.json; do
    sudo install -o "$old" -m600 "previous/Ringmeow.$ext" "$stage/previous.$ext"
    sudo install -o "$old" -m600 "dist/Ringmeow.$ext" "$stage/candidate.$ext"
  done
  sudo systemd-run --wait --pipe -p IPAddressDeny=any -p IPAddressAllow=localhost \
    python3 -I "/usr/lib/$old/auto-update.py"
}
# Updaters before 1.0.0 refuse a renamed package under Upgrade from file
# (their offline dependency check runs apt with --no-remove). Online updates
# install it directly, so this runs the installed updater's own online steps
# after the download: the same signature checks, then apply() with its
# backup and rollback.
upgrade_like_online() {
  local stage status=0
  stage=$(sudo mktemp -d "/var/lib/$old-updater/test-XXXXXX")
  for ext in deb deb.sigstore.json; do
    sudo install -m600 "previous/Ringmeow.$ext" "$stage/previous.$ext"
    sudo install -m600 "dist/Ringmeow.$ext" "$stage/candidate.$ext"
  done
  sudo systemd-run --wait --pipe -p IPAddressDeny=any -p IPAddressAllow=localhost \
    python3 -I -c '
import fcntl, importlib.util, os, sys
from pathlib import Path
sys.dont_write_bytecode = True  # leave nothing behind in the package folder
spec = importlib.util.spec_from_file_location("updater", sys.argv[1])
u = importlib.util.module_from_spec(spec)
spec.loader.exec_module(u)
os.environ["WHATSSIP_UPDATER"] = os.environ["RINGMEOW_UPDATER"] = "1"
stage = Path(sys.argv[2])
candidate, previous = stage / "candidate.deb", stage / "previous.deb"
for package in (candidate, previous):
    u.verify_signature(package, Path(str(package) + ".sigstore.json"), offline=True)
installed, current = u.installed_package()
assert (u.package_field(previous, "Package"), u.package_field(previous, "Version")) == (installed, current)
u.run("dpkg", "--compare-versions", u.package_field(candidate, "Version"), "gt", current)
u.dashboard_ready(installed)
with (u.ROOT / "update.lock").open("a") as lock:
    fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
    with u.update_call_lock() as idle:
        assert idle
        u.apply(candidate, previous)
' "/usr/lib/$old/auto-update.py" "$stage" || status=$?
  sudo rm -rf -- "$stage"
  return "$status"
}
expect_previous_restored() {
  test "$(dpkg-query -W -f='${db:Status-Abbrev}|${Version}' "$old")" = "ii |${previous#v}"
  sudo systemctl is-active "$old"
  test "$(id -u "$old"):$(id -g "$old")" = "$account"
  test "$before" = "$(fingerprint "$old")"
  test "$before_settings" = "$(settings "$old")"
  sudo test -f "/etc/fail2ban/jail.d/$old-dashboard.local"
  sudo test ! -e "/var/lib/$old-update-settings/local-update"
  login check
}

upgrade=upgrade_from_file
if [[ $old != "$new" ]]; then
  upgrade=upgrade_like_online
  # 0. Upgrade from file refuses the renamed package and changes nothing.
  if upgrade_from_file; then exit 1; fi
  expect_previous_restored
  sudo test ! -e /var/lib/ringmeow

  # 1. The move stops part of the way through (a ringmeow group already
  # exists): the update is rolled back and the old names are put back.
  sudo groupadd --system ringmeow
  if "$upgrade"; then exit 1; fi
  expect_previous_restored
  sudo test ! -e /var/lib/ringmeow-update-settings
  sudo test ! -e /var/lib/ringmeow-call.lock
  sudo test ! -e /etc/fail2ban/jail.d/ringmeow-dashboard.local
  sudo groupdel ringmeow

  # 2. Everything has moved but the new service cannot start: rolled back.
  sudo install -d /etc/systemd/system/ringmeow.service.d
  printf '[Service]\nExecStartPre=/bin/false\n' | sudo tee /etc/systemd/system/ringmeow.service.d/test-failure.conf >/dev/null
  sudo systemctl daemon-reload
  if "$upgrade"; then exit 1; fi
  expect_previous_restored
  if id ringmeow 2>/dev/null; then exit 1; fi
  sudo test ! -e /var/lib/ringmeow
  sudo rm -r /etc/systemd/system/ringmeow.service.d
  sudo systemctl daemon-reload
fi

# 3. The upgrade succeeds.
"$upgrade"
test "$(dpkg-query -W -f='${db:Status-Abbrev}|${Version}' ringmeow)" = "ii |$version"
sudo systemctl is-active ringmeow
test "$(id -u ringmeow):$(id -g ringmeow)" = "$account"
test "$before" = "$(fingerprint ringmeow)"
test "$before_settings" = "$(settings ringmeow)"
login check
if [[ $old != "$new" ]]; then
  if id whatssip 2>/dev/null; then exit 1; fi
  sudo test ! -e /var/lib/whatssip
  # Releases from 0.1.89-1 keep the jail for the new package to move across.
  if dpkg --compare-versions "${previous#v}" ge 0.1.89-1; then
    sudo grep -qx '\[ringmeow-dashboard\]' /etc/fail2ban/jail.d/ringmeow-dashboard.local
    sudo test ! -e /etc/fail2ban/jail.d/whatssip-dashboard.local
  fi
  # The new updater then finishes the move once the old one is done.
  sudo install -d -m700 /var/lib/ringmeow-updater
  printf '%s 03:00\n' "$(date +%F)" | sudo tee /var/lib/ringmeow-updater/last-check >/dev/null
  sudo systemd-run --wait --pipe -p IPAddressDeny=any -p IPAddressAllow=localhost \
    python3 -I /usr/lib/ringmeow/auto-update.py
  case "$(dpkg-query -W -f='${db:Status-Status}' whatssip 2>/dev/null || true)" in
    ''|not-installed) ;;
    *) exit 1 ;;
  esac
  if sudo test -e /usr/lib/whatssip; then exit 1; fi
  for leftover in /var/lib/whatssip-updater /var/lib/whatssip-update-settings /var/lib/whatssip-call.lock /etc/whatssip; do
    if sudo test -e "$leftover" || sudo test -L "$leftover"; then exit 1; fi
  done
  sudo systemctl is-active ringmeow
  login check
fi
