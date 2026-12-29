#!/usr/bin/env bash
# Setup menu option 13 for real: Ringmeow on Debian 12 with systemd (in a
# privileged Docker container), upgraded to Debian 13, restarted, then checked
# (once with a problem, then again after fixing it): Ringmeow and its settings
# as they were, and nothing left behind except the log.
#   bash .github/scripts/test-os-upgrade.sh path/to/Ringmeow.deb
# OS_UPGRADE_TEST_HOOK_DIR (optional, for a local proxy): a folder with setup.sh,
# run once in the Debian 12 image before anything is installed.
set -euo pipefail
package=$(realpath "$1")
script=$(cd "$(dirname "$0")/../.." && pwd)/install.sh
name=ringmeow-os-upgrade-test
image=ringmeow-os-upgrade-test:debian12
log=/var/log/ringmeow-os-upgrade.log

cleanup() {
  status=$?
  if [ "$status" -ne 0 ] && docker exec "$name" test -e "$log" 2>/dev/null; then
    echo "--- The last 120 lines of $log"
    docker exec "$name" tail -n 120 "$log" || true
  fi
  docker rm -f "$name" "$name-base" >/dev/null 2>&1 || true
  docker image rm -f "$image" >/dev/null 2>&1 || true
}
trap cleanup EXIT
cleanup

hook=()
[ -z "${OS_UPGRADE_TEST_HOOK_DIR:-}" ] || hook=(-v "$(realpath "$OS_UPGRADE_TEST_HOOK_DIR"):/hook:ro")
docker run --name "$name-base" --network host "${hook[@]}" debian:12 sh -euc '
  [ ! -f /hook/setup.sh ] || sh /hook/setup.sh
  export DEBIAN_FRONTEND=noninteractive
  apt-get -o Acquire::Retries=3 update
  apt-get -o Acquire::Retries=3 install -y --no-install-recommends systemd systemd-sysv dbus ca-certificates curl python3 procps
  apt-get clean
  # A Docker build detail that stops services starting; real computers do not have it.
  rm -f /usr/sbin/policy-rc.d'
docker commit "$name-base" "$image" >/dev/null
docker rm "$name-base" >/dev/null

boot() {
  for _ in $(seq 1 90); do
    state=$(docker exec "$name" systemctl is-system-running 2>/dev/null || true)
    case "$state" in running|degraded) return 0 ;; esac
    sleep 2
  done
  echo "systemd did not finish starting: $state" >&2
  docker exec "$name" systemctl --failed --no-pager || true
  return 1
}
in_box() { docker exec -i "$name" "$@"; }

docker run -d --name "$name" --network host --privileged --cgroupns=host \
  -v /sys/fs/cgroup:/sys/fs/cgroup:rw --tmpfs /run --tmpfs /run/lock \
  --stop-signal SIGRTMIN+3 "$image" /sbin/init >/dev/null
boot
docker cp "$package" "$name:/root/Ringmeow.deb"
docker cp "$script" "$name:/root/install.sh"

in_box sh -euc '
  export DEBIAN_FRONTEND=noninteractive
  apt-get -o Acquire::Retries=3 update
  apt-get -o Acquire::Retries=3 install -y /root/Ringmeow.deb
  for _ in $(seq 1 30); do systemctl is-active --quiet ringmeow.service && break; sleep 2; done
  systemctl is-active ringmeow.service
  # Settings a package removed before the upgrade left behind: kept as they are.
  apt-get install -y nano && apt-get remove -y nano
  dpkg-query -W -f="\${db:Status-Abbrev}\n" nano | grep -qx "rc "
  # A package source that is not Debian'"'"'s: left exactly as it is.
  mkdir -p /opt/extra && : > /opt/extra/Packages
  echo "deb [trusted=yes] file:/opt/extra ./" > /etc/apt/sources.list.d/extra.list
  apt-get -o Acquire::Retries=3 update
  grep -qx "VERSION_CODENAME=bookworm" /etc/os-release'
settings_before=$(in_box sh -c 'find /etc/ringmeow /var/lib/ringmeow/tls -type f -exec sha256sum {} + | sort')
test -n "$settings_before"

echo '--- Upgrade (menu option 13, every question answered yes), stopped hard during step 4'
in_box env RINGMEOW_OS_UPGRADE_IN_CONTAINER=yes sh /root/install.sh os-upgrade start --confirmed > /tmp/os-upgrade-first.txt 2>&1 &
first=$!
for _ in $(seq 1 1200); do
  in_box grep -q '^Step 4 of 5' /var/lib/ringmeow-os-upgrade/steps 2>/dev/null && break
  sleep 0.5
done
# Stopped while dpkg is part way through unpacking a package (half installed),
# the hardest point to carry on from. Looked for and stopped in one go, and
# looked at again once it has stopped: if the package was just finished, the
# upgrade carries on and is stopped again. A run that never gets there proves
# nothing about it, so it fails.
half_installed() { in_box sh -c "dpkg-query -W -f='\${db:Status-Abbrev}\n' 2>/dev/null | grep -q '^.H'"; }
half=no
for attempt in 1 2 3 4 5 6; do
  in_box sh -c '
    for _ in $(seq 1 6000); do
      if dpkg-query -W -f="\${db:Status-Abbrev}\n" 2>/dev/null | grep -q "^.H"; then
        systemctl kill --signal=SIGKILL ringmeow-os-upgrade.service 2>/dev/null
        exit 0
      fi
      systemctl is-active --quiet ringmeow-os-upgrade.service || exit 0
      sleep 0.05
    done' || :
  # Stopped mid-unpack, systemd can fail to signal a process that is busy
  # writing (Input/output error); kill again until the service has stopped.
  stopped=no
  for _ in $(seq 1 30); do
    in_box systemctl kill --signal=SIGKILL ringmeow-os-upgrade.service 2>/dev/null || :
    if ! in_box systemctl is-active --quiet ringmeow-os-upgrade.service; then stopped=yes; break; fi
    sleep 1
  done
  [ "$stopped" = yes ] || { echo 'the upgrade service could not be stopped' >&2; exit 1; }
  in_box sh -c "dpkg-query -W -f='\${binary:Package} \${db:Status-Abbrev}\n' | awk 'substr(\$2, 2, 1) !~ /[inc]/'" || :
  if half_installed; then half=yes; break; fi
  echo "Stop $attempt came just after a package was finished; stopping again."
  if wait "$first"; then echo 'the interrupted run should report a problem' >&2; exit 1; fi
  in_box env RINGMEOW_OS_UPGRADE_IN_CONTAINER=yes sh /root/install.sh os-upgrade start --confirmed >> /tmp/os-upgrade-first.txt 2>&1 &
  first=$!
  for _ in $(seq 1 120); do
    in_box systemctl is-active --quiet ringmeow-os-upgrade.service && break
    sleep 0.5
  done
done
[ "$half" = yes ] || { echo 'no package was half installed when the upgrade stopped, so that was not tested' >&2; exit 1; }
if wait "$first"; then echo 'the interrupted run should report a problem' >&2; exit 1; fi
cat /tmp/os-upgrade-first.txt
grep -F 'Step 4 of 5: upgrading the core packages' /tmp/os-upgrade-first.txt
test "$(in_box sh /root/install.sh os-upgrade status)" = failed
# Automatic updates stay held after the failure (Debian 13 sources are in place).
in_box sh -euc '
  test -e /var/lib/ringmeow-os-upgrade/hold
  for unit in apt-daily apt-daily-upgrade ringmeow-update ringmeow-nightly-check; do
    test -f "/etc/systemd/system/$unit.service.d/ringmeow-os-upgrade.conf"
  done
  systemctl start ringmeow-update.service
  test "$(systemctl show -p ConditionResult --value ringmeow-update.service)" = no
  test "$(stat -c %a /var/lib/ringmeow-os-upgrade/sources-backup)" = 700'


echo '--- Option 13 again carries on from where it stopped'
in_box env RINGMEOW_OS_UPGRADE_IN_CONTAINER=yes sh /root/install.sh os-upgrade start --confirmed | tee /tmp/os-upgrade-run.txt
grep -F 'Carrying on with the upgrade from where it stopped' /tmp/os-upgrade-run.txt
in_box systemctl is-active ringmeow-update.timer
# Still held until the check after the restart.
in_box test -e /var/lib/ringmeow-os-upgrade/hold
grep -F "These package sources are not Debian's own" /tmp/os-upgrade-first.txt
grep -F '/etc/apt/sources.list.d/extra.list: file:/opt/extra ./' /tmp/os-upgrade-first.txt
grep -F 'Step 5 of 5: upgrading everything else' /tmp/os-upgrade-run.txt
grep -F 'The upgrade to Debian 13 has finished. Restart the computer to complete it.' /tmp/os-upgrade-run.txt
test "$(in_box sh /root/install.sh os-upgrade status)" = restart-needed
in_box sh -euc '
  grep -qx "VERSION_CODENAME=trixie" /etc/os-release
  systemctl is-enabled ringmeow-os-upgrade-check.service
  test "$(cat /etc/apt/sources.list.d/extra.list)" = "deb [trusted=yes] file:/opt/extra ./"
  grep -q "^Suites: trixie trixie-updates$" /etc/apt/sources.list.d/debian.sources
  grep -q "^Suites: trixie-security$" /etc/apt/sources.list.d/debian.sources
  dpkg-query -W -f="\${db:Status-Abbrev}\n" ringmeow | grep -qx "ii "'

echo '--- Restart, with Ringmeow updates switched off so the check finds a problem'
in_box systemctl disable ringmeow-update.timer
docker restart -t 60 "$name" >/dev/null
boot
for _ in $(seq 1 120); do
  in_box grep -q '^RESULT: ' "$log" && break
  sleep 5
done
in_box cat "$log" | tail -n 25
in_box grep -qx 'Ringmeow updates: NOT running' "$log"
in_box grep -E '^RESULT: [0-9-]+ The upgrade to Debian 13 finished, but check: Ringmeow updates\. Choose option 13 to check again after fixing it\.$' "$log"
test "$(in_box sh /root/install.sh os-upgrade status)" = check-failed
# Automatic updates go on again; what was running before stays recorded.
in_box sh -euc '
  test ! -e /var/lib/ringmeow-os-upgrade/hold
  test ! -e /etc/systemd/system/apt-daily.service.d
  test ! -e /etc/systemd/system/ringmeow-os-upgrade-check.service
  grep -qx "Ringmeow updates=ringmeow-update.timer" /var/lib/ringmeow-os-upgrade/before'

echo '--- Fixed, then option 13 checks again (without tidying up again)'
in_box systemctl enable --now ringmeow-update.timer
# Something you change yourself meanwhile is left alone by the second check.
in_box sh -euc 'DEBIAN_FRONTEND=noninteractive apt-get -o Acquire::Retries=3 install -y vim-tiny && apt-get remove -y vim-tiny'
in_box env RINGMEOW_OS_UPGRADE_IN_CONTAINER=yes sh /root/install.sh os-upgrade start --confirmed | tee /tmp/os-upgrade-recheck.txt
grep -F 'Once it is fixed, option 13 checks again' /tmp/os-upgrade-recheck.txt
in_box grep -E '^RESULT: [0-9-]+ The upgrade to Debian 13 finished and everything that was running before is running again\.$' "$log"
test "$(in_box grep -c 'Tidying up$' "$log")" = 1
test "$(in_box grep -c '^Ringmeow updates: ' "$log")" = 2
test "$(in_box grep -c '^Ringmeow: ' "$log")" = 2
in_box sh -c 'dpkg-query -W -f="\${db:Status-Abbrev}\n" vim-tiny' | grep -qx 'rc '
in_box env DEBIAN_FRONTEND=noninteractive apt-get purge -y --autoremove vim-tiny
in_box grep -qx 'Ringmeow: running' "$log"
in_box grep -qx 'Ringmeow updates: running' "$log"

echo '--- Nothing left behind'
in_box sh -euc '
  test ! -e /var/lib/ringmeow-os-upgrade
  test ! -e /etc/systemd/system/ringmeow-os-upgrade-check.service
  test -z "$(find /etc/systemd -name "ringmeow-os-upgrade*")"
  test ! -e /etc/systemd/system/ringmeow-update.service.d
  test ! -e /etc/systemd/system/apt-daily.service.d
  systemctl list-units --all --no-legend "ringmeow-os-upgrade*" | grep -q . && exit 1
  systemctl list-unit-files --no-legend "ringmeow-os-upgrade*" | grep -q . && exit 1
  test -z "$(find /var/cache/apt/archives -name "*.deb")"
  test -z "$(find /etc -xdev \( -name "*.dpkg-dist" -o -name "*.dpkg-old" -o -name "*.ucf-dist" -o -name "*.ucf-old" -o -name "*.ringmeow-new" \))"
  # Only the settings that were left before the upgrade remain.
  test "$(dpkg-query -W -f="\${db:Status-Abbrev} \${binary:Package}\n" | awk "\$1 == \"rc\" { print \$2 }")" = nano
  LC_ALL=C apt-get -s autoremove | grep -q "^0 upgraded, 0 newly installed, 0 to remove"
  test "$(stat -c %a /var/log/ringmeow-os-upgrade.log)" = 644
  test "$(cat /etc/apt/sources.list.d/extra.list)" = "deb [trusted=yes] file:/opt/extra ./"'

echo '--- Ringmeow as it was'
in_box sh -euc '
  grep -qx "VERSION_CODENAME=trixie" /etc/os-release
  dpkg-query -W -f="\${db:Status-Abbrev}\n" ringmeow | grep -qx "ii "
  systemctl is-active ringmeow.service
  systemctl is-active ringmeow-update.timer
  curl --retry 10 --retry-connrefused --retry-delay 1 -fsS -o /dev/null http://127.0.0.1:8443/login'
settings_after=$(in_box sh -c 'find /etc/ringmeow /var/lib/ringmeow/tls -type f -exec sha256sum {} + | sort')
test "$settings_before" = "$settings_after"
test "$(in_box sh /root/install.sh os-upgrade status)" = none
in_box env RINGMEOW_OS_UPGRADE_IN_CONTAINER=yes sh /root/install.sh os-upgrade start < /dev/null | tee /tmp/os-upgrade-after.txt
grep -F 'This computer already runs Debian 13 (trixie), the latest version.' /tmp/os-upgrade-after.txt
grep -F 'Last upgrade: ' /tmp/os-upgrade-after.txt
echo 'Debian 12 to 13: Ringmeow and its settings kept, checks passed, nothing left behind but the log.'
