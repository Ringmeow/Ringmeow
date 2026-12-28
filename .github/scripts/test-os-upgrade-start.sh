#!/bin/sh
# Before the Debian 12 to 13 upgrade (setup menu option 13) changes anything,
# it waits for updates already at work, which systemd calls "activating" for
# a oneshot, and records how the computer is. An attempt that stopped before
# any Debian 13 package was installed must not leave an old record behind: a
# package you removed since would lose its settings after the upgrade. Runs
# the real functions against a stand-in systemctl; needs no root.
set -eu
script=$(cd "$(dirname "$0")/../.." && pwd)/install.sh
T=$(mktemp -d)
trap 'rm -rf -- "$T"' EXIT
mkdir "$T/bin" "$T/state"
helper=$(sed -n '/^os_upgrade_helper_text() {/,/^RINGMEOW_OS_UPGRADE_HELPER$/p' "$script")
printf '%s\n' "$helper" | sed -n '/^held_units=/p;/^at_work()/,/^}/p;/^wait_for_updates()/,/^}/p;/^record_baselines()/,/^}/p' > "$T/functions.sh"
for name in held_units= 'at_work()' 'wait_for_updates()' 'record_baselines()'; do
  grep -qF "$name" "$T/functions.sh" || { echo "FAIL: $name not found"; exit 1; }
done
# Waiting comes after the hold and before the record and the first package.
order=$(printf '%s\n' "$helper" | sed -n '/^cmd_run()/,/^}/p' |
  grep -oE '^  (hold_updates|wait_for_updates|record_baselines)|dpkg --configure -a|^    repair_packages' | head -n 5 | tr -d ' ' | tr '\n' ' ')
[ "$order" = 'hold_updates wait_for_updates record_baselines dpkg--configure-a repair_packages ' ] || { echo "FAIL: the order is $order"; exit 1; }

# The mark of the switch is there before the hold that depends on it.
marks=$(printf '%s\n' "$helper" | sed -n '/^cmd_run()/,/^}/p' | grep -oE '(touch|:( >)?) "\$state/(switching|hold)"' | tr -d ':> "' | tr '\n' ' ')
[ "$marks" = 'touch$state/switching $state/hold ' ] || { echo "FAIL: the marks are written as $marks"; exit 1; }

# A unit is at work until its file is gone; sleeping finishes it.
cat > "$T/bin/systemctl" <<'EOF'
#!/bin/sh
[ "$1 $2 $3" = 'show --property=ActiveState --value' ] || exit 3
if [ -e "$T/$4" ]; then cat "$T/$4"; else echo inactive; fi
EOF
printf '#!/bin/sh\necho slept >> "$T/slept"\nrm -f "$T"/*.service\n' > "$T/bin/sleep"
chmod +x "$T/bin/"*
export T
for unit in apt-daily.service apt-daily-upgrade.service ringmeow-update.service ringmeow-nightly-check.service unattended-upgrades-run.service; do
  for how in activating active deactivating; do
    rm -f "$T/slept"; echo "$how" > "$T/$unit"
    PATH="$T/bin:$PATH" sh -c '. "$T/functions.sh"; wait_for_updates' > "$T/out"
    if [ ! -e "$T/slept" ] || ! grep -qx "Waiting for $unit to finish." "$T/out"; then echo "FAIL: did not wait for $unit ($how)"; exit 1; fi
  done
done
rm -f "$T/slept"; echo failed > "$T/apt-daily.service"
PATH="$T/bin:$PATH" sh -c '. "$T/functions.sh"; wait_for_updates'
if [ -e "$T/slept" ]; then echo 'FAIL: waited for a unit that had failed'; exit 1; fi

record() {
  state="$T/state" now=$1 sh -c '. "$T/functions.sh"
    obsolete() { echo "obsolete $now"; }; leftover_settings() { echo "settings $now"; }; spare_copies() { echo "spare $now"; }
    record_baselines'
}
is() { [ "$(cat "$T/state/$1-before")" = "$1 $2" ] || { echo "FAIL ($3): $(cat "$T/state/$1-before")"; exit 1; }; }
record first; record second
for list in obsolete settings spare; do is "$list" second 'stopped before anything changed'; done
: > "$T/state/switched"; record third
is obsolete second 'sources switched'; is settings third 'sources switched'; is spare third 'sources switched'
: > "$T/state/upgrading"; record fourth
is obsolete second 'part way'; is settings third 'part way'; is spare third 'part way'
rm "$T/state/spare-before"; record fifth
is spare fifth 'never recorded'
echo 'The upgrade waits for updates at work and records the computer as it is before the first change.'
