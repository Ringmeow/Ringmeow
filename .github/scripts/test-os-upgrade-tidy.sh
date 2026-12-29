#!/bin/sh
# The tidy-up after the Debian 12 to 13 upgrade (setup menu option 13) is
# worked out once and tried again until it finishes. Trying again must use
# the computer as it is then: a package installed again keeps its settings,
# a spare settings copy changed since is kept, a package marked as wanted
# stays, and nothing is removed when apt's dry run fails or would remove
# more than the packages still no longer needed. Runs the real tidy-up
# block against stand-in dpkg, dpkg-query and apt-get; needs no root.
set -eu
script=$(cd "$(dirname "$0")/../.." && pwd)/install.sh
T=$(mktemp -d)
trap 'rm -rf -- "$T"' EXIT
helper=$(sed -n '/^os_upgrade_helper_text() {/,/^RINGMEOW_OS_UPGRADE_HELPER$/p' "$script")
mkdir -p "$T/bin"
{
  echo 'set -u'
  printf '%s\n' "$helper" | sed -n '/^spare_copies()/,/^leftover_settings()/p;/^settings_untouched()/,/^}/p' | sed "s#find /etc #find $T/etc #;s#/var/lib/ucf/#$T/ucf/#g"
  echo 'step() { :; }; fail() { echo "FAIL: $1"; exit 1; }'
  # Removing a package leaves its settings: ii becomes rc.
  echo 'apt_get() {
    echo "apt-get $*" >> "$T/log"
    [ "$1" = remove ] || return 0
    shift
    for p; do sed "s/^ii \\($p\\(:amd64\\)\\{0,1\\}\\)$/rc \\1/" "$T/status" > "$T/status.new" && mv "$T/status.new" "$T/status"; done
    # liba has no settings files, so nothing of it is left.
    sed -i "/^rc liba$/d" "$T/status"
  }'
  printf '%s\n' "$helper" | sed -n '/^  if \[ ! -e "\$state\/tidy-ok" \]; then/,/^  \[ -e "\$state\/tidy-ok" \] || problems=/p'
  echo 'echo "problems=${problems:-none}"'
} > "$T/tidy.sh"
grep -q 'dpkg --purge' "$T/tidy.sh"
grep -q 'find /etc ' "$T/tidy.sh" && { echo 'FAIL: spare copies would be looked for in the real /etc'; exit 1; }
cat > "$T/bin/dpkg-query" <<'EOF'
#!/bin/sh
case "$*" in
  *Status-Abbrev*) cat "$T/status" ;;
  # With a package name: that package's settings files only.
  *Conffiles*' liba'|*Conffiles*' libb') ;;
  *Conffiles*' oldpkg'|*Conffiles*' oldpkg:amd64') [ ! -e "$T/queryfail" ] || exit 1
    if [ -e "$T/oldline" ]; then cat "$T/oldline"; else echo " $T/etc/old.conf $(echo old | /usr/bin/md5sum | cut -d" " -f1)"; fi ;;
  *Conffiles*' otherpkg') echo " $T/etc/other.conf $(echo other | /usr/bin/md5sum | cut -d' ' -f1) obsolete" ;;
  *Conffiles*' reinstalled'|*Conffiles*' ringmeow') ;;
  *Conffiles*) cat "$T/conffiles" ;;
esac
EOF
cat > "$T/bin/apt-get" <<'EOF'
#!/bin/sh
case "$*" in
  "-s autoremove") [ ! -e "$T/autofail" ] || { echo 'E: broken packages'; exit 100; }
    for p in $(cat "$T/autoremovable"); do echo "Remv $p [1]"; done ;;
  -s\ remove*) [ ! -e "$T/simfail" ] || { echo 'E: broken packages'; exit 100; }
    shift 2; for p in "$@" $(cat "$T/simextra" 2>/dev/null); do echo "Remv $p [1]"; done ;;
esac
EOF
printf '#!/bin/sh\n[ "$*" != --print-architecture ] || { echo amd64; exit 0; }\necho "dpkg $*" >> "$T/log"\n' > "$T/bin/dpkg"
chmod +x "$T/bin/"*
export T PATH="$T/bin:$PATH"

# Planned before an interruption: settings of oldpkg and reinstalled, two
# spare copies, and liba and libb no longer needed. Since then reinstalled
# was installed again, b.conf.dpkg-dist was changed and libb marked wanted.
scenario() {
  rm -rf -- "${T:?}/etc" "$T/state" "$T/log" "$T/simfail" "$T/simextra" "$T/autofail" "$T/queryfail" "$T/oldline" "$T/ucf" "$T/bin/md5sum"
  mkdir -p "$T/etc" "$T/state"
  printf 'oldpkg\nreinstalled\n' > "$T/state/tidy-purge"
  echo old > "$T/etc/old.conf"; echo other > "$T/etc/other.conf"
  echo packaged > "$T/etc/a.conf.dpkg-dist"
  echo changed > "$T/etc/b.conf.dpkg-dist"
  printf '%s\n' "$T/etc/a.conf.dpkg-dist" "$T/etc/b.conf.dpkg-dist" > "$T/state/tidy-spare"
  printf 'liba\nlibb\n' > "$T/state/tidy-autoremove"
  : > "$T/state/tidy-plan"; : > "$T/state/spare-before"
  printf 'rc oldpkg\nii reinstalled\nii liba\nii libb\n' > "$T/status"
  printf ' %s %s\n' "$T/etc/a.conf" "$(echo packaged | md5sum | cut -d' ' -f1)" "$T/etc/b.conf" "$(echo packaged | md5sum | cut -d' ' -f1)" > "$T/conffiles"
  echo liba > "$T/autoremovable"
}
expect() { grep -qxF -- "$1" "$2" || { echo "FAIL ($name): expected '$1' in $2:"; cat "$2"; exit 1; }; }
kept() {
  expect "Settings of $1, which was removed, were changed on this computer, so they were kept. To remove them: sudo dpkg --purge $1" "$T/out"
  expect 'problems=none' "$T/out"
}
refuse() { if grep -qF -- "$1" "$2"; then echo "FAIL ($name): did not expect '$1' in $2:"; cat "$2"; exit 1; fi; }

name='retry after changes'; scenario
state="$T/state" sh "$T/tidy.sh" > "$T/out"
expect 'apt-get remove liba' "$T/log"
expect 'dpkg --purge oldpkg' "$T/log"
refuse 'reinstalled' "$T/log"; refuse 'libb' "$T/log"
[ ! -e "$T/etc/a.conf.dpkg-dist" ] && [ -e "$T/etc/b.conf.dpkg-dist" ] || { echo "FAIL ($name): spare copies"; exit 1; }
expect 'problems=none' "$T/out"; [ -e "$T/state/tidy-ok" ]

name='dry run fails'; scenario; touch "$T/simfail"
state="$T/state" sh "$T/tidy.sh" > "$T/out"
refuse 'apt-get remove' "$T/log"; expect 'problems=tidying up did not finish' "$T/out"; [ ! -e "$T/state/tidy-ok" ]

name='dry run removes more'; scenario; echo libb > "$T/simextra"
state="$T/state" sh "$T/tidy.sh" > "$T/out"
refuse 'apt-get remove' "$T/log"; expect 'problems=tidying up did not finish' "$T/out"; [ ! -e "$T/state/tidy-ok" ]

name='list of unneeded packages fails'; scenario; touch "$T/autofail"
state="$T/state" sh "$T/tidy.sh" > "$T/out"
refuse 'apt-get remove' "$T/log"; expect 'problems=tidying up did not finish' "$T/out"; [ ! -e "$T/state/tidy-ok" ]

# The plan cannot be finished: nothing is removed, the checks still run (so
# automatic updates go on again), and trying again finishes it without
# adding a package you removed yourself in between.
name='plan cannot be worked out'; scenario; touch "$T/autofail"
rm "$T/state/tidy-plan" "$T/state/tidy-purge" "$T/state/tidy-spare" "$T/state/tidy-autoremove"; : > "$T/state/settings-before"
state="$T/state" sh "$T/tidy.sh" > "$T/out" || { echo "FAIL ($name): stopped before the checks"; cat "$T/out"; exit 1; }
expect 'problems=tidying up did not finish' "$T/out"; refuse 'FAIL:' "$T/out"
[ ! -e "$T/log" ] && [ ! -e "$T/state/tidy-plan" ] && [ ! -e "$T/state/tidy-ok" ] && [ -e "$T/etc/a.conf.dpkg-dist" ] || { echo "FAIL ($name): something was removed"; exit 1; }
name='plan finished on the next try'; rm "$T/autofail"
printf 'rc oldpkg\nrc otherpkg\nii liba\n' > "$T/status"
state="$T/state" sh "$T/tidy.sh" > "$T/out"
expect 'problems=none' "$T/out"; expect 'dpkg --purge oldpkg' "$T/log"; expect 'apt-get remove liba' "$T/log"; refuse 'otherpkg' "$T/log"

# Stopped after every list was made but before the plan was: a package no
# longer needed since then is yours to remove, not the upgrade's.
name='stopped just before the plan'; scenario
rm "$T/state/tidy-plan"; printf 'liba\n' > "$T/state/tidy-autoremove"
printf 'liba\nlibb\n' > "$T/autoremovable"
state="$T/state" sh "$T/tidy.sh" > "$T/out"
expect 'apt-get remove liba' "$T/log"; refuse 'libb' "$T/log"; expect 'problems=none' "$T/out"

# Settings you changed, before the upgrade or between two tries, are kept. A
# settings file already gone (a purge stopped part way) is no change.
name='settings edited before a retry'; scenario
printf 'oldpkg\notherpkg\n' > "$T/state/tidy-purge"; printf 'rc oldpkg\nrc otherpkg\n' > "$T/status"
echo edited > "$T/etc/old.conf"; rm "$T/etc/other.conf"
state="$T/state" sh "$T/tidy.sh" > "$T/out"
expect 'dpkg --purge otherpkg' "$T/log"; refuse 'oldpkg' "$T/log"
kept oldpkg

# The settings cannot be checked: kept, and tidying up is not finished.
edited() {
  scenario; printf 'oldpkg\notherpkg\n' > "$T/state/tidy-purge"; printf 'rc oldpkg\nrc otherpkg\n' > "$T/status"
  echo edited > "$T/etc/old.conf"
}
unchecked() {
  state="$T/state" sh "$T/tidy.sh" > "$T/out" 2>&1
  if [ -e "$T/log" ]; then refuse 'oldpkg' "$T/log"; fi
  expect 'Could not check the settings of oldpkg, so they were left alone.' "$T/out"
  expect 'problems=tidying up did not finish' "$T/out"; [ ! -e "$T/state/tidy-ok" ]
}
name='settings files cannot be listed'; edited; touch "$T/queryfail"; unchecked; expect 'dpkg --purge otherpkg' "$T/log"
name='settings files cannot be read'; edited; rm "$T/etc/old.conf"; mkdir "$T/etc/old.conf"
unchecked; expect 'dpkg --purge otherpkg' "$T/log"; rmdir "$T/etc/old.conf"
name='settings listed in a form not known'; edited; echo " $T/etc/old.conf something else" > "$T/oldline"; unchecked; expect 'dpkg --purge otherpkg' "$T/log"
# A file name with spaces, with and without dpkg's flags after the checksum.
for flags in '' ' obsolete' ' remove-on-upgrade' ' obsolete remove-on-upgrade'; do
  for content in same edited; do
    name="settings file with spaces, $content, flags:$flags"; edited; rm "$T/etc/old.conf"
    echo same > "$T/etc/old settings obsolete.conf"
    echo "$content" > "$T/etc/old settings obsolete.conf"
    echo " $T/etc/old settings obsolete.conf $(echo same | md5sum | cut -d' ' -f1)$flags" > "$T/oldline"
    state="$T/state" sh "$T/tidy.sh" > "$T/out" 2>&1; expect 'problems=none' "$T/out"
    if [ "$content" = same ]; then expect 'dpkg --purge oldpkg otherpkg' "$T/log"
    else expect 'dpkg --purge otherpkg' "$T/log"; kept oldpkg; fi
  done
done
# Settings files that ucf looks after (a package can use both).
ucf_files() {
  mkdir -p "$T/ucf"; echo shipped > "$T/etc/ucf.conf"
  printf '%s  %s\n' "$(md5sum < "$T/etc/ucf.conf" | cut -d' ' -f1)" "$T/etc/ucf.conf" > "$T/ucf/hashfile"
  printf 'someoneelse\t%s\noldpkg\t%s\n' "$T/etc/b.conf.dpkg-dist" "$T/etc/ucf.conf" > "$T/ucf/registry"
}
name='ucf file untouched'; scenario; ucf_files
state="$T/state" sh "$T/tidy.sh" > "$T/out" 2>&1; expect 'dpkg --purge oldpkg' "$T/log"; expect 'problems=none' "$T/out"
name='ucf file changed'; scenario; ucf_files; echo mine > "$T/etc/ucf.conf"
state="$T/state" sh "$T/tidy.sh" > "$T/out" 2>&1; refuse 'dpkg --purge' "$T/log"; kept oldpkg
name='ucf file with no checksum'; scenario; ucf_files; : > "$T/ucf/hashfile"
state="$T/state" sh "$T/tidy.sh" > "$T/out" 2>&1; refuse 'dpkg --purge' "$T/log"; kept oldpkg
for content in same mine; do
  name="ucf file with spaces, $content"; scenario; ucf_files; mv "$T/etc/ucf.conf" "$T/etc/ucf  settings.conf"
  sed -i 's/ucf\.conf/ucf  settings.conf/' "$T/ucf/hashfile" "$T/ucf/registry"
  [ "$content" = same ] || echo mine > "$T/etc/ucf  settings.conf"
  state="$T/state" sh "$T/tidy.sh" > "$T/out" 2>&1
  if [ "$content" = same ]; then expect 'dpkg --purge oldpkg' "$T/log"; else refuse 'dpkg --purge' "$T/log"; kept oldpkg; fi
done
# A package no longer needed is removed, and its settings go only if they
# were never changed; apt leaves out this computer's own architecture.
for installed in oldpkg oldpkg:amd64; do for content in same mine; do
  name="no longer needed ($installed), $content"; scenario; ucf_files; : > "$T/state/tidy-purge"
  echo "ii $installed" > "$T/status"; echo oldpkg > "$T/autoremovable"; echo oldpkg > "$T/state/tidy-autoremove"
  [ "$content" = same ] || echo mine > "$T/etc/ucf.conf"
  state="$T/state" sh "$T/tidy.sh" > "$T/out" 2>&1
  expect 'apt-get remove oldpkg' "$T/log"; refuse 'apt-get purge' "$T/log"
  if [ "$content" = same ]; then expect "dpkg --purge $installed" "$T/log"; else refuse 'dpkg --purge' "$T/log"; kept "$installed"; fi
done; done
name='ucf records cannot be read'; edited; echo old > "$T/etc/old.conf"; ucf_files; rm "$T/ucf/hashfile"
state="$T/state" sh "$T/tidy.sh" > "$T/out" 2>&1; refuse 'dpkg --purge' "$T/log"; expect 'problems=tidying up did not finish' "$T/out"

name='Ringmeow marked automatic'; scenario
printf 'liba\nringmeow\n' > "$T/autoremovable"; printf 'liba\nringmeow\n' > "$T/state/tidy-autoremove"
printf 'oldpkg\nringmeow\n' > "$T/state/tidy-purge"; printf 'rc oldpkg\nrc ringmeow\n' > "$T/status"
state="$T/state" sh "$T/tidy.sh" > "$T/out"
refuse 'ringmeow' "$T/log"; expect 'apt-get remove liba' "$T/log"; expect 'dpkg --purge oldpkg' "$T/log"

name='dry run removes Ringmeow'; scenario; echo ringmeow > "$T/simextra"; printf 'liba\nringmeow\n' > "$T/state/tidy-autoremove"; printf 'liba\nringmeow\n' > "$T/autoremovable"
state="$T/state" sh "$T/tidy.sh" > "$T/out"
refuse 'apt-get remove' "$T/log"; expect 'problems=tidying up did not finish' "$T/out"

echo 'OS upgrade tidy-up: retries remove only what is still the upgrade'"'"'s own; failed or too-wide dry runs remove nothing; Ringmeow is never removed.'
