#!/bin/sh
# Around the Debian 12 to 13 upgrade (setup menu option 13): Ringmeow is not
# uninstalled while the upgrade needs it; a hard stop never leaves automatic
# updates paused without a word; and removing obsolete programs afterwards
# removes only what was shown, never Ringmeow. Runs the real code against
# stand-ins; needs no root.
set -eu
script=$(cd "$(dirname "$0")/../.." && pwd)/install.sh
T=$(mktemp -d)
trap 'rm -rf -- "$T"' EXIT
mkdir -p "$T/bin" "$T/state"
export T PATH="$T/bin:$PATH"
fail() { echo "FAIL: $1"; cat "$T/out"; exit 1; }

# Uninstall: from the first line of its branch to before the package goes.
{
  echo 'os_upgrade_status() { cat "$T/status"; }; usage() { exit 2; }'
  echo 'backup_restore() { echo backup >> "$T/log"; }'
  echo 'case "$1" in'
  sed -n '/^  uninstall)$/,/^    status=\$(dpkg-query/p' "$script" | sed '$d'
  echo '  echo removing >> "$T/log" ;; esac'
} > "$T/uninstall.sh"
grep -q 'operation=purge' "$T/uninstall.sh"
for status in running checking restart-needed; do
  echo "$status" > "$T/status"
  for how in '' '--purge' '--backup file'; do
    rm -f "$T/log"
    # shellcheck disable=SC2086 # two words on purpose
    if echo DELETE | sh "$T/uninstall.sh" uninstall $how > "$T/out" 2>&1; then fail "uninstall $how went ahead ($status)"; fi
    grep -q 'so Ringmeow was not uninstalled' "$T/out" || fail "uninstall $how says nothing ($status)"
    [ ! -e "$T/log" ] || fail "uninstall $how did something first ($status)"
  done
done
for status in none failed check-failed check-stopped; do
  echo "$status" > "$T/status"; rm -f "$T/log"
  sh "$T/uninstall.sh" uninstall > "$T/out" 2>&1 || fail "uninstall refused ($status)"
  grep -qx removing "$T/log" || fail "uninstall stopped ($status)"
done

# The removal itself: refused while an upgrade is being started (its lock),
# runs, or waits for a restart, also when it began after the check above.
{
  echo 'os_upgrade_state="$T/state"; os_upgrade_unit=up; os_upgrade_check_unit=check; operation=${OPERATION:-remove}; there=${THERE:-yes}'
  echo 'run_as_root() { "$@"; }'
  sed -n "/^      # Under the lock the upgrade starts with/,/^      ' sh .*\"\$there\"\$/p" "$script" | sed "s#/run/ringmeow-os-upgrade.lock#$T/lock#"
} > "$T/remove.sh"
grep -q 'apt-get .* -y -- ringmeow' "$T/remove.sh"; grep -qF "$T/lock" "$T/remove.sh"
printf '#!/bin/sh\n[ -e "$T/active" ]\n' > "$T/bin/systemctl"
printf '#!/bin/sh\necho "apt-get $*" >> "$T/log"\nflock -n "$T/lock" true && echo unlocked >> "$T/log"; :\n' > "$T/bin/apt-get"
chmod +x "$T/bin/"*
rm -f "$T/log"; sh "$T/remove.sh" > "$T/out" 2>&1 || fail 'the removal was refused with no upgrade'
grep -q 'remove -y -- ringmeow' "$T/log" || fail 'nothing was removed'
if grep -q unlocked "$T/log"; then fail 'an upgrade could start during the removal'; fi
refused() { [ ! -e "$T/log" ] && grep -q 'so Ringmeow was not uninstalled' "$T/out" || fail "removed although $1"; }
rm -f "$T/log"; : > "$T/active"; if sh "$T/remove.sh" > "$T/out" 2>&1; then fail 'no error'; fi; refused 'the upgrade runs'; rm "$T/active"
echo restart-needed > "$T/state/status"; if sh "$T/remove.sh" > "$T/out" 2>&1; then fail 'no error'; fi; refused 'it waits for a restart'; rm "$T/state/status"
if flock "$T/lock" sh "$T/remove.sh" > "$T/out" 2>&1; then fail 'no error'; fi; refused 'the upgrade is being started'

# After an upgrade whose check found a problem or was stopped, that check no
# longer waits for the Ringmeow that was just removed, and it runs only once
# the lists say so: the removal changes them under its lock (CodeRabbit,
# PR #29).
helper=$(sed -n '/^os_upgrade_helper_text() {/,/^RINGMEOW_OS_UPGRADE_HELPER$/p' "$script")
{
  echo 'state="$T/state"'
  printf '%s\n' "$helper" | sed -n '/^cmd_ringmeow_removed()/,/^}/p'
  echo '[ "$1" = ringmeow-removed ] || exit 2'
  echo 'flock -n "$T/lock" true && echo unlocked >> "$T/log"'
  echo cmd_ringmeow_removed
} > "$T/state/helper.sh"
echo check-failed > "$T/state/status"
printf 'Ringmeow=ringmeow.service\nRingmeow updates=ringmeow-update.timer\nSSH=ssh.service\n' | tee "$T/state/before" > "$T/state/outstanding"
rm -f "$T/log"; sh "$T/remove.sh" > "$T/out" 2>&1 || { cat "$T/out"; fail 'an ordinary uninstall after the upgrade'; }
for list in before outstanding; do
  [ "$(cat "$T/state/$list")" = 'SSH=ssh.service' ] || fail "the check still expects Ringmeow ($list)"
done
if grep -q unlocked "$T/log"; then fail 'the lists were changed without the lock'; fi
# Deleting everything when the package is already gone: no apt, the same lists
# under the same lock, and nothing after it touches them again (Codex).
echo 'Ringmeow=ringmeow.service' | tee "$T/state/before" > "$T/state/outstanding"; rm -f "$T/log"
echo SSH=ssh.service >> "$T/state/before"
if OPERATION=purge THERE=no flock "$T/lock" sh "$T/remove.sh" > "$T/out" 2>&1; then fail 'no error'; fi; refused 'the check holds the lock'
grep -q '^Ringmeow' "$T/state/before" || fail 'the lists were changed while the check held the lock'
OPERATION=purge THERE=no sh "$T/remove.sh" > "$T/out" 2>&1 || { cat "$T/out"; fail 'deleting everything without the package'; }
[ "$(cat "$T/state/before")" = SSH=ssh.service ] && [ ! -s "$T/state/outstanding" ] || fail 'the check still expects Ringmeow (package gone)'
[ ! -s "$T/log" ] || { cat "$T/log"; fail 'apt ran for a package that is gone, or the lock was free'; }
grep -q 'run_as_root test -e "\$os_upgrade_state/before"; }; then$' "$script" || fail 'deleting everything skips the lists when the package is gone'
[ "$(grep -c 'ringmeow-removed 9>&-' "$script")" = 1 ] && ! grep -q 'os_upgrade_helper ringmeow-removed' "$script" || fail 'the lists are changed in another place too'
# A removal that failed changes nothing.
echo 'Ringmeow=ringmeow.service' > "$T/state/before"
cp "$T/bin/apt-get" "$T/apt-get.good"; printf '#!/bin/sh\nexit 1\n' > "$T/bin/apt-get"
if sh "$T/remove.sh" > "$T/out" 2>&1; then fail 'a failed removal went unnoticed'; fi
grep -q '^Ringmeow' "$T/state/before" || fail 'taken off the list although it is still installed'
mv "$T/apt-get.good" "$T/bin/apt-get"; rm -rf "$T/state"; mkdir "$T/state"
# And the check waits for that lock before it changes anything.
{
  echo 'state="$T/state"; log="$T/check.log"'
  echo 'set_status() { echo "$1" >> "$T/said"; }; step() { :; }; codename() { echo bookworm; }; remove_check_unit() { :; }'
  echo 'fail() { echo "FAIL: $1"; exit 1; }'
  printf '%s\n' "$helper" | sed -n '/^cmd_after_restart()/,/^}/p' | sed "s#/run/ringmeow-os-upgrade.lock#$T/lock#;s/flock -w 1800/flock -w 1/"
  echo cmd_after_restart
} > "$T/check.sh"
grep -qF "$T/lock" "$T/check.sh"
if flock "$T/lock" sh "$T/check.sh"; then fail 'the check ran during a removal'; fi
[ ! -e "$T/said" ] || fail 'the check changed its state during a removal'
sh "$T/check.sh" || :
grep -qx checking "$T/said" || fail 'the check did not start with the lock free'

# Checking again, when removing the notes took the helper or the whole folder
# along (CodeRabbit, PR #35): it is written again first. One that cannot be
# written again is used as it is.
{
  echo 'os_upgrade_state="$T/state"; os_upgrade_check_unit=check; run_as_root() { "$@"; }'
  echo 'os_upgrade_helper_text() { echo "echo the helper"; }'
  sed -n '/^os_upgrade_check_again() {/,/^}/p' "$script"
  echo os_upgrade_check_again
} > "$T/again.sh"
printf '#!/bin/sh\necho "$*" >> "$T/log"; sh "$T/state/helper.sh" >> "$T/log"\n' > "$T/bin/systemd-run"; chmod +x "$T/bin/systemd-run"
for left in nothing folder helper unwritable; do
  rm -rf "$T/state" "$T/log"
  case "$left" in nothing) ;; *) mkdir "$T/state" ;; esac
  case "$left" in helper) echo 'echo an old one' > "$T/state/helper.sh" ;; unwritable) echo 'echo the helper' > "$T/state/helper.sh"; mkdir "$T/state/helper.sh.new" ;; esac
  sh "$T/again.sh" > "$T/out" 2>&1 || fail "the check did not start again ($left)"
  grep -qx -- "--unit=check --collect --quiet /bin/sh $T/state/helper.sh after-restart" "$T/log" && grep -qx 'the helper' "$T/log" || { cat "$T/log"; fail "the check ran without its helper ($left)"; }
done
rm -rf "$T/state" "$T/log"; mkdir -p "$T/state/helper.sh.new"
if sh "$T/again.sh" > "$T/out" 2>&1; then fail 'no error without a helper'; fi
[ ! -e "$T/log" ] && grep -q 'Could not start the check' "$T/out" || fail 'it does not say that the check did not start'
[ "$(grep -c 'os_upgrade_check_again || return 1' "$script")" = 2 ] && [ "$(grep -c 'helper.sh" after-restart' "$script")" = 1 ] || fail 'the check is started without its helper somewhere'
grep -qF '{ rm -rf --one-file-system -- "$state"/sources-backup* && rm -f "$state/status" && rm -rf --one-file-system -- "$state"; }' "$script" || fail 'a stop while the notes are removed leaves a check that never ends'
rm -rf "$T/state" "$T/log"

# Deleting everything also takes what a stop while those notes were removed
# left behind, but never the files of an upgrade that has just begun
# (CodeRabbit, PR #35).
{
  echo 'os_upgrade_state="$T/state"; os_upgrade_log="$T/upgrade.log"; os_upgrade_unit=up; os_upgrade_check_unit=check'
  echo 'run_as_root() { "$@"; }; os_upgrade_status() { cat "$T/status"; }'
  sed -n '/^os_upgrade_purge() {/,/^}/p' "$script" | sed "s#/run/ringmeow-os-upgrade.lock#$T/lock#"
  echo os_upgrade_purge
} > "$T/purge.sh"
grep -qF "$T/lock" "$T/purge.sh"
leftover() { rm -rf "$T/state"; mkdir -p "$T/state/sources-backup"; : > "$T/state/before"; : > "$T/upgrade.log"; echo none > "$T/status"; }
leftover; sh "$T/purge.sh" > "$T/out" 2>&1 || fail 'the purge failed'
[ ! -e "$T/state" ] && [ ! -e "$T/upgrade.log" ] && [ ! -s "$T/out" ] || fail 'files of the finished upgrade were left behind'
sh "$T/purge.sh" > "$T/out" 2>&1 && [ ! -s "$T/out" ] || fail 'the purge fails with nothing there'
kept() { [ -d "$T/state/sources-backup" ] && [ -e "$T/upgrade.log" ] || fail "files were deleted although $1"; }
leftover; flock "$T/lock" sh "$T/purge.sh" > "$T/out" 2>&1; kept 'an upgrade is being started'; grep -q 'were kept' "$T/out" || fail 'kept without a word'
leftover; : > "$T/active"; sh "$T/purge.sh" > "$T/out" 2>&1; rm "$T/active"; kept 'an upgrade runs'
leftover; echo running > "$T/state/status"; sh "$T/purge.sh" > "$T/out" 2>&1; kept 'an upgrade has begun'
for status in failed running check-failed restart-needed; do
  leftover; echo "$status" > "$T/status"; sh "$T/purge.sh" > "$T/out" 2>&1; kept "it is not finished ($status)"
done
# When the notes cannot be deleted, their log stays, and the uninstall does not
# say that everything is gone (CodeRabbit, PR #35).
{
  echo 'rm() { case "$*" in *"$T/state"*) echo "rm: cannot remove notes" >&2; return 1 ;; esac; command rm "$@"; }'
  sed 's/^run_as_root() .*/run_as_root() { case "$1" in sh) shift 2; body=$1; shift 2; set -- "$@"; ( eval "$body" ) ;; *) "$@" ;; esac; }; os_upgrade_status() { cat "$T\/status"; }/; /^os_upgrade_purge$/d' "$T/purge.sh"
  echo 'operation=purge'
  sed -n '/^    if \[ "$operation" = purge \]; then$/,/^    else$/p' "$script" | sed "s#/var/lib/ringmeow\$#$T/data#; s/^    else\$/    fi/"
} > "$T/uninstalled.sh"
grep -q 'if ! os_upgrade_purge' "$T/uninstalled.sh" && grep -qF -- "-- $T/data" "$T/uninstalled.sh" || fail 'the end of the uninstall was not found'
leftover; mkdir -p "$T/data"
if sh "$T/uninstalled.sh" > "$T/out" 2>&1; then cat "$T/out"; fail 'the uninstall succeeds although notes were left behind'; fi
kept 'the notes could not be deleted'
grep -qF "but not all notes of the upgrade to Debian 13 in $T/state (see the error above)" "$T/out" && ! grep -q "rm -rf" "$T/out" && ! grep -q 'local data were removed' "$T/out" || { cat "$T/out"; fail 'it says that everything is gone'; }
[ ! -e "$T/data" ] || fail 'the data of Ringmeow was kept'
sed -i '/^rm() /d' "$T/uninstalled.sh"; leftover
sh "$T/uninstalled.sh" > "$T/out" 2>&1 && [ ! -e "$T/state" ] && [ ! -e "$T/upgrade.log" ] && grep -q 'local data were removed' "$T/out" || { cat "$T/out"; fail 'the uninstall failed'; }
rm -rf "$T/state" "$T/upgrade.log" "$T/status"

# Watching an upgrade: while the C library is replaced, systemctl and sleep
# can fail to start. That is not the end of it (seen in CI, 2026-12-28).
{
  echo 'set -e; os_upgrade_state="$T/state"; os_upgrade_log=log'
  echo 'os_upgrade_show_steps() { :; }'
  echo 'os_upgrade_status() { n=$(cat "$T/turn"); echo $((n + 1)) > "$T/turn"; sed -n "${n}p" "$T/turns"; }'
  echo 'sleep() { echo "sleep $1" >> "$T/log"; [ ! -e "$T/nosleep" ] || { rm "$T/nosleep"; return 1; }; }'
  sed -n '/^os_upgrade_watch() {/,/^}/p' "$script"
  echo 'os_upgrade_watch; cat "$T/turn"'
} > "$T/watch.sh"
mkdir -p "$T/state"; : > "$T/state/steps"
watched() { printf '%s\n' "$@" > "$T/turns"; echo 1 > "$T/turn"; rm -f "$T/log"; sh "$T/watch.sh" | tail -n 1; }
: > "$T/nosleep"
seen=$(watched running failed failed failed running failed running restart-needed restart-needed restart-needed restart-needed running)
[ "$seen" = 12 ] || fail "the watch ended at look $seen"
: > "$T/nosleep"
seen=$(watched failed failed failed failed failed running)
[ "$seen" = 6 ] || fail "a pause that never was counted ($seen)"
rm -rf "$T/state"

# Automatic updates after a hard stop.
{
  echo 'os_upgrade_state="$T/state"; os_upgrade_run_hold="$T/run-hold"'
  echo 'os_upgrade_helper() { echo "helper $*" >> "$T/log"; [ ! -e "$T/helperfail" ]; }'
  sed -n '/^os_upgrade_paused_updates() {/,/^}/p' "$script"
  echo os_upgrade_paused_updates
} > "$T/paused.sh"
paused() { rm -rf "$T/log" "$T/run-hold" "$T/state"; mkdir "$T/state"; for mark; do : > "$T/$mark"; done; sh "$T/paused.sh" > "$T/out" 2>&1; }
paused; [ ! -s "$T/out" ] && [ ! -e "$T/log" ] || fail 'not paused, but it said something'
for marks in state/hold run-hold; do
  paused "$marks"; grep -qx 'helper release-updates' "$T/log" || fail "still paused ($marks)"
  grep -q 'they are on again' "$T/out" || fail "released without saying so ($marks)"
done
for mark in switching switched; do
  paused state/hold "state/$mark"; [ ! -e "$T/log" ] || fail "released too early ($mark)"
  grep -q 'stay paused until option 13' "$T/out" || fail "paused without saying so ($mark)"
done
: > "$T/helperfail"; paused state/hold; grep -q 'could not be switched on again' "$T/out" || fail 'a failed release was not reported'
# The helper itself never releases them while the sources may be Debian 13's.
grep -q '^  release-updates) release_if_safe ;;$' "$script"

# Removing obsolete programs: what was shown, and nothing else.
{
  echo 'os_upgrade_log="$T/upgrade.log"; ask_yes_no() { answer=yes; }'
  echo 'run_as_root() { echo "$*" >> "$T/log"; }'
  sed -n '/^os_upgrade_last_result() {/,/^}/p' "$script"
  echo os_upgrade_last_result
} > "$T/result.sh"
printf '==== Upgrade to Debian 13 started x ====\nKEPT: oldprog\n' > "$T/upgrade.log"
# Held at its version: installed all the same (CodeRabbit, PR #29).
printf '#!/bin/sh\ncase "$*" in *Status-Abbrev*) printf "hi " ;; *) printf "installed ok" ;; esac\n' > "$T/bin/dpkg-query"
printf '#!/bin/sh\ncat "$T/plan"; [ ! -e "$T/simfail" ]\n' > "$T/bin/apt-get"
chmod +x "$T/bin/"*
rm -f "$T/log"; printf 'Purg oldprog [1]\nPurg oldprog-data [1]\n' > "$T/plan"
sh "$T/result.sh" > "$T/out" 2>&1
grep -qx '  oldprog-data' "$T/out" || fail 'the plan was not shown'
grep -q 'purge oldprog$' "$T/log" || fail 'the program was not removed'
if grep -q autoremove "$T/log"; then fail 'more was removed than was shown'; fi
for line in 'Purg ringmeow [1]' 'Remv ringmeow:arm64 [1]'; do
  rm -f "$T/log"; printf 'Purg oldprog [1]\n%s\n' "$line" > "$T/plan"
  sh "$T/result.sh" > "$T/out" 2>&1
  [ ! -e "$T/log" ] || fail "Ringmeow could be removed by: $line"
done
printf 'Purg oldprog [1]\n' > "$T/plan"; : > "$T/simfail"
sh "$T/result.sh" > "$T/out" 2>&1
[ ! -e "$T/log" ] || fail 'removed after a failed dry run'
rm -f "$T/simfail"
# A run nobody answers is told, and asked nothing (CodeRabbit, PR #34).
sed 's/^os_upgrade_last_result$/os_upgrade_last_result confirmed/; s/ask_yes_no() { answer=yes; }/ask_yes_no() { echo asked >> "$T\/log"; answer=yes; }/' "$T/result.sh" > "$T/confirmed.sh"
rm -f "$T/log"; sh "$T/confirmed.sh" > "$T/out" 2>&1
grep -q ' oldprog$' "$T/out" || fail 'a confirmed run did not name the program'
[ ! -e "$T/log" ] || fail 'a confirmed run asked or removed something'
[ "$(grep -c 'os_upgrade_last_result "$confirmed"' "$script")" = 4 ] || fail 'a caller does not pass on that nobody answers'
# A later check with nothing left clears the earlier list (CodeRabbit, PR #34).
printf 'KEPT: \n' >> "$T/upgrade.log"
rm -f "$T/log"; sh "$T/result.sh" > "$T/out" 2>&1
if [ -s "$T/out" ] || [ -e "$T/log" ]; then fail 'an old list came back after a check without one'; fi
if grep -B1 "printf 'KEPT: %s" "$script" | grep -q 'if \['; then fail 'an empty result is not written down'; fi
echo 'Uninstall waits for the upgrade, paused updates are released or explained, and only what was shown is removed.'
