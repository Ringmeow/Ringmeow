#!/usr/bin/env bash
# Tests the optional virus protection in install.sh (menu option 11) on a
# disposable machine with systemd: turn on, detect the EICAR test file,
# quarantine, real-time protection, and complete removal.
set -euo pipefail
# Checks read all of the output (grep without -q), so pipefail never sees a
# command stopped early by a closed pipe.
test -s /etc/apt/sources.list.d/ubuntu.sources
sudo apt-get -o Acquire::Retries=3 -o Dir::Etc::sourcelist=/etc/apt/sources.list.d/ubuntu.sources -o Dir::Etc::sourceparts=- update
# Large runner tool caches would only make the quick scan slow.
sudo rm -rf /opt/hostedtoolcache /usr/local/lib/android /usr/local/share/boost /usr/share/dotnet
if dpkg-query -W -f='${db:Status-Status}' clamav 2>/dev/null | grep -qx installed; then
  echo 'ClamAV is preinstalled on this runner; the removal check needs a clean machine.' >&2
  exit 1
fi
sudo sh install.sh security-check | tee /tmp/security-check
grep -q 'Nothing was changed.' /tmp/security-check
if sudo sh install.sh antivirus status; then exit 1; fi

sudo sh install.sh antivirus on
sudo sh install.sh antivirus status | tee /tmp/av-status
grep -q '^Virus protection: on' /tmp/av-status
grep -q '^Virus definitions: version' /tmp/av-status
grep -q '^Automatic weekly scan: on' /tmp/av-status
test "$(systemctl is-active clamav-freshclam.service)" = active
systemctl is-enabled --quiet ringmeow-antivirus-scan.timer
test -x /usr/local/sbin/ringmeow-antivirus

# EICAR: the standard harmless antivirus test file, built from two
# halves so this workflow file itself never looks like one.
eicar() { printf '%s%s' 'X5O!P%@AP[4\PZX54(P^)7CC)7}$EICAR' '-STANDARD-ANTIVIRUS-TEST-FILE!$H+H*' | sudo tee "$1" >/dev/null; }
sudo mkdir -p /home/ringmeow-av-test
# Runner machines hold gigabytes of tools; scan just the test folder.
printf '/home/ringmeow-av-test\n' | sudo tee /etc/ringmeow-antivirus/quick-scan-paths >/dev/null
eicar /home/ringmeow-av-test/eicar.com
sudo sh install.sh antivirus scan quick | tee /tmp/av-scan
grep -q '1 threat(s) FOUND' /tmp/av-scan
sudo sh install.sh antivirus report | tee /tmp/av-report
grep -q '/home/ringmeow-av-test/eicar.com: .* FOUND' /tmp/av-report

sudo sh install.sh antivirus quarantine add | tee /tmp/av-quarantine
test ! -e /home/ringmeow-av-test/eicar.com
sudo sh install.sh antivirus quarantine list | grep -- '/home/ringmeow-av-test/eicar.com' >/dev/null
sudo sh install.sh antivirus quarantine restore 1
test -f /home/ringmeow-av-test/eicar.com
sudo sh install.sh antivirus quarantine add
sudo sh install.sh antivirus quarantine empty
sudo sh install.sh antivirus quarantine list | grep -- 'The quarantine is empty.' >/dev/null
sudo sh install.sh antivirus update | tee /tmp/av-update
grep -q "^Virus definitions now: version" /tmp/av-update
sudo sh install.sh antivirus schedule off
if systemctl is-enabled --quiet ringmeow-antivirus-scan.timer; then exit 1; fi
sudo sh install.sh antivirus schedule on

sudo sh install.sh antivirus realtime on
# The scanner's AppArmor profile must be told it may read Ringmeow's settings.
if [ -f /etc/apparmor.d/usr.sbin.clamd ]; then
  sudo grep -qxF '/etc/clamav/ringmeow-clamd.conf r,' /etc/apparmor.d/local/usr.sbin.clamd
fi
systemctl is-active --quiet clamav-daemon.service
found=no
for attempt in $(seq 1 40); do
  eicar "/home/ringmeow-av-test/realtime-$attempt.com"
  sleep 5
  if sudo grep -q 'realtime-.*FOUND' /var/log/ringmeow-antivirus/realtime.log 2>/dev/null; then found=yes; break; fi
done
if [ "$found" != yes ]; then
  sudo journalctl -u ringmeow-antivirus-realtime -u clamav-daemon --no-pager | tail -n 60
  exit 1
fi
# With the scanner service running, scans use it.
eicar /home/ringmeow-av-test/eicar-again.com
sudo sh install.sh antivirus scan quick | tee /tmp/av-scan-clamd
grep -q 'threat(s) FOUND' /tmp/av-scan-clamd
sudo sh install.sh antivirus report | grep -- 'Threats found by real-time protection' >/dev/null
sudo sh install.sh antivirus realtime off
if systemctl is-active --quiet clamav-daemon.service; then exit 1; fi

sudo sh install.sh antivirus remove
for path in /usr/local/sbin/ringmeow-antivirus /var/lib/ringmeow-antivirus /var/log/ringmeow-antivirus \
  /etc/ringmeow-antivirus /etc/logrotate.d/ringmeow-antivirus /var/lib/clamav /etc/clamav \
  /etc/systemd/system/ringmeow-antivirus-scan@.service /etc/systemd/system/ringmeow-antivirus-scan.timer \
  /etc/systemd/system/ringmeow-antivirus-realtime.service /etc/systemd/system/clamav-daemon.service.d; do
  if sudo test -e "$path"; then echo "Left behind: $path" >&2; exit 1; fi
done
if sudo test -f /etc/apparmor.d/local/usr.sbin.clamd && sudo grep -q ringmeow /etc/apparmor.d/local/usr.sbin.clamd; then
  echo "Left behind: Ringmeow's AppArmor lines" >&2; exit 1
fi
for package in clamav clamav-freshclam clamav-daemon clamdscan clamav-base; do
  if dpkg-query -W -f='${db:Status-Status}' "$package" 2>/dev/null | grep -qx installed; then echo "Still installed: $package" >&2; exit 1; fi
done
if sudo sh install.sh antivirus status; then exit 1; fi
echo "Virus protection: ok"
