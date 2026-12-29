#!/bin/sh
# Carrying on after the Debian 12 to 13 upgrade stopped (setup menu option
# 13 again) finishes the half-installed packages. It may remove packages
# Debian 13 replaces (libssl3 by libssl3t64), but never Ringmeow, whatever
# state dpkg has Ringmeow in and however apt names it. Runs the real repair
# block against stand-in dpkg-query and apt-get; needs no root.
set -eu
script=$(cd "$(dirname "$0")/../.." && pwd)/install.sh
T=$(mktemp -d)
trap 'rm -rf -- "$T"' EXIT
helper=$(sed -n '/^os_upgrade_helper_text() {/,/^RINGMEOW_OS_UPGRADE_HELPER$/p' "$script")
mkdir -p "$T/bin" "$T/state"
{
  echo 'set -u'
  echo "state=$T/state"
  printf '%s\n' "$helper" | sed -n '/^installed()/p;/^from_debian_13()/p;/^early_sources=/p;/^repair_packages()/,/^}/p;/^keeps_ringmeow()/,/^}/p;/^half_installed()/,/^}/p;/^finish_failed()/,/^}/p;/^finish_packages()/,/^}/p;/^unfinished()/,/^}/p;/^package_states()/p;/^record_packages()/,/^}/p;/^roll_back()/,/^}/p'
  echo 'resumed=${RESUMED:-yes}'
  echo 'fail() { echo "FAIL: $1"; exit 1; }'
  echo 'recover_sources() { echo "sources put back" >> "$T/log"; }'
  # $T/aptfail: apt-get fails; $T/aptchange: after changing a package first;
  # $T/needsname: only naming the package for reinstalling works.
  echo 'apt_get() {
    echo "apt-get $*" >> "$T/log"
    [ "$1" != update ] || return 0
    [ ! -e "$T/aptchange" ] || echo "libnew ii" >> "$T/status"
    if [ -e "$T/needsname" ]; then
      case "$*" in *--reinstall*) sed "s/iUR/ii/" "$T/status" > "$T/status.new"; mv "$T/status.new" "$T/status" ;; *) return 100 ;; esac
    fi
    [ ! -e "$T/aptfail" ]
  }'
  echo 'dpkg() { :; }'
  echo repair_packages
  echo 'echo finished'
} > "$T/resume.sh"
grep -q 'finish_packages install --reinstall' "$T/resume.sh"
sh -n "$T/resume.sh"
cat > "$T/bin/dpkg-query" <<'EOF'
#!/bin/sh
# With a package name: its status letters, as dpkg-query prints them.
for last; do :; done
case "$last" in
  -*) cat "$T/status" ;;
  *) awk -v p="$last" '$1 == p { printf "%-3s", $2 }' "$T/status" ;;
esac
EOF
# apt-get -s answers from $T/plan, or from $T/plan-reinstall when packages
# are named for reinstalling; $T/refuse makes the plain repair fail.
cat > "$T/bin/apt-get" <<'EOF'
#!/bin/sh
case "$*" in
  "-s -f install") [ ! -e "$T/refuse" ] || { echo 'E: Unmet dependencies'; exit 100; }; cat "$T/plan" ;;
  -s*--reinstall*) cat "$T/plan-reinstall" ;;
esac
EOF
chmod +x "$T/bin/dpkg-query" "$T/bin/apt-get"
export T PATH="$T/bin:$PATH"

run() { rm -f "$T/log" "$T/state/upgrading" "$T/state/packages-before"; again; }
again() { rm -f "$T/log"; sh "$T/resume.sh" > "$T/out" 2>&1 || :; }

for state in ii iU iF iHR; do
  for name in 'Remv ringmeow [1.0.34-1]' 'Remv ringmeow:arm64 [1.0.34-1]' 'Purg ringmeow [1.0.34-1]'; do
    printf 'ringmeow %s\nlibc6:amd64 iHR\n' "$state" > "$T/status"
    printf 'Inst libc6 [2.36] (2.41 Debian:13)\n%s\n' "$name" > "$T/plan"
    run
    grep -q 'FAIL: finishing the half-installed packages would remove Ringmeow' "$T/out" ||
      { echo "FAIL: Ringmeow ($state) could be removed by: $name"; cat "$T/out"; exit 1; }
    if grep -q 'install' "$T/log"; then echo "FAIL: apt-get ran after a plan removing Ringmeow ($state, $name)"; exit 1; fi
    # Nothing from Debian 13 was installed yet: its sources go back.
    grep -qx 'sources put back' "$T/log"
  done
done

# A replaced library may go; it is listed, and the repair runs.
printf 'ringmeow ii\nlibssl3:arm64 ii\n' > "$T/status"
printf 'Inst libssl3t64 (3.5 Debian:13)\nRemv libssl3 [3.0] [ringmeow:arm64 ]\n' > "$T/plan"
run
grep -q '^finished$' "$T/out" || { echo 'FAIL: the libssl3 replacement was refused'; cat "$T/out"; exit 1; }
grep -q 'removes: libssl3' "$T/out"
grep -qx 'apt-get -f install' "$T/log"
[ -e "$T/state/upgrading" ]

# apt's own repair first; the half-installed packages are named only when it
# cannot repair without them, and the reinstall plan is checked the same way.
printf 'ringmeow iF\nlibc6:amd64 iHR\n' > "$T/status"
: > "$T/refuse"
printf 'Inst libc6 [2.36] (2.41 Debian:13)\n' > "$T/plan-reinstall"
run
grep -q '^finished$' "$T/out" || { cat "$T/out"; exit 1; }
grep -qx 'apt-get -f install --reinstall libc6:amd64' "$T/log"
printf 'Inst libc6 [2.36] (2.41 Debian:13)\nRemv ringmeow:amd64 [1.0.34-1]\n' > "$T/plan-reinstall"
run
grep -q 'FAIL: finishing the half-installed packages would remove Ringmeow' "$T/out"
if grep -q 'install' "$T/log"; then exit 1; fi

# Stopped at the very end of unpacking (iUR), apt plans the plain repair, but
# dpkg refuses to set the package up: it is then installed again by name.
rm "$T/refuse"; : > "$T/needsname"
printf 'ringmeow ii\nbase-files iUR\n' > "$T/status"
printf 'Conf base-files (13.8 Debian:13)\n' > "$T/plan"
printf 'Inst base-files [13.8] (13.8 Debian:13)\n' > "$T/plan-reinstall"
run
grep -q '^finished$' "$T/out" || { echo 'FAIL: a package that needs a reinstall kept the upgrade from carrying on'; cat "$T/out"; exit 1; }
grep -qx 'apt-get -f install --reinstall base-files' "$T/log"
grep -qx 'base-files ii' "$T/status"
: > "$T/aptfail"
printf 'ringmeow ii\nbase-files iUR\n' > "$T/status"
rm "$T/needsname"
run
grep -q 'FAIL: could not finish installing' "$T/out"
grep -qx 'apt-get -f install --reinstall base-files' "$T/log"
grep -qx 'sources put back' "$T/log" || { echo 'FAIL: the reinstall failed with nothing changed, but the sources were not put back'; exit 1; }
: > "$T/aptchange"
run
grep -q 'FAIL: could not finish installing' "$T/out"
if grep -q 'sources put back' "$T/log"; then echo 'FAIL: the sources were put back after the failed reinstall changed a package'; exit 1; fi
rm "$T/aptfail" "$T/aptchange"; : > "$T/refuse"

# The repair fails (a lock, for example). Before any package changed, the
# Debian 12 sources go back, also when an earlier run had already marked the
# upgrade as started; once a package changed, they never do.
rm "$T/refuse"; : > "$T/aptfail"
printf 'ringmeow ii\nlibc6:amd64 iU\n' > "$T/status"
printf 'Inst libc6 [2.36] (2.41 Debian:13)\n' > "$T/plan"
run
grep -q 'FAIL: could not finish installing' "$T/out"
grep -qx 'sources put back' "$T/log" || { echo 'FAIL: nothing changed, but the sources were not put back'; exit 1; }
sort "$T/status" > "$T/state/packages-before"; : > "$T/state/upgrading"
again
grep -qx 'sources put back' "$T/log" || { echo 'FAIL: marked as started with nothing changed, but the sources were not put back'; exit 1; }
: > "$T/aptchange"
run
grep -q 'FAIL: could not finish installing' "$T/out"
if grep -q 'sources put back' "$T/log"; then echo 'FAIL: the sources were put back after a package changed'; exit 1; fi
rm -f "$T/state/packages-before"; : > "$T/state/upgrading"
again
if grep -q 'sources put back' "$T/log"; then echo 'FAIL: the sources were put back without knowing the packages from before'; exit 1; fi

# Stopped while Debian 12 was still being brought up to date: the same repair,
# with Ringmeow kept, but it is no part of the upgrade (CodeRabbit, PR #29).
rm -f "$T/aptfail" "$T/aptchange"; export RESUMED=no
printf 'ringmeow ii\nlibc6:amd64 iHR\n' > "$T/status"
printf 'Inst libc6 [2.36] (2.36-9 Debian:12.12/oldstable)\n' > "$T/plan"
cp "$T/plan" "$T/plan-reinstall"
run
grep -q '^finished$' "$T/out" || { echo 'FAIL: Debian 12 was not repaired'; cat "$T/out"; exit 1; }
grep -qx 'apt-get -f install' "$T/log"
grep -qx 'apt-get install --reinstall libc6:amd64' "$T/log"
if [ -e "$T/state/upgrading" ] || [ -e "$T/state/packages-before" ]; then echo 'FAIL: a Debian 12 repair was marked as the upgrade'; exit 1; fi
printf 'Inst libc6 [2.36] (2.41 Debian:13)\n' > "$T/plan"
run
grep -q 'FAIL: some package sources already point to Debian 13' "$T/out"
if grep -q 'install' "$T/log" 2>/dev/null; then echo 'FAIL: a Debian 13 package was installed before the switch'; exit 1; fi
printf 'Inst libc6 [2.36] (2.36-9 Debian:12)\nRemv ringmeow [2.0.0-1]\n' > "$T/plan"
run
grep -q 'FAIL: finishing the half-installed packages would remove Ringmeow' "$T/out"
printf 'Inst libc6 [2.36] (2.36-9 Debian:12)\n' > "$T/plan"; : > "$T/aptfail"
run
grep -q 'FAIL: could not finish installing' "$T/out"
if grep -q 'sources put back' "$T/log"; then echo 'FAIL: put back sources that were never switched'; exit 1; fi

echo 'Carrying on after a stop finishes the packages and never removes Ringmeow.'
