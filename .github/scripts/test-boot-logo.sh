#!/bin/bash
# Tests the start-up logo on a disposable Ubuntu or Debian machine that starts
# with GRUB: turning it on adds the theme, the theme setting, the GRUB drop-in
# and the initramfs files; turning it off puts everything back. Also checks the
# Raspberry Pi command line editing on a copy. Run as root from the repository.
set -euo pipefail
trap 'echo "FAIL at line $LINENO: $BASH_COMMAND" >&2' ERR
export LC_ALL=C
grub_cfg=/etc/default/grub.d/ringmeow-boot-logo.cfg
theme=/usr/share/plymouth/themes/ringmeow
state=/var/lib/ringmeow-boot-logo

newest_initrd() { find /boot -maxdepth 1 -name 'initrd.img-*' -printf '%T@ %p\n' | sort -nr | head -n 1 | cut -d' ' -f2; }
fail() { echo "FAIL: $*" >&2; exit 1; }
plymouth_before=$(dpkg-query -W -f='${db:Status-Status}' plymouth 2>/dev/null || echo none)
conf_before=$(cat /etc/plymouth/plymouthd.conf 2>/dev/null || echo NONE)
grub_before=$(grep -c 'splash' /boot/grub/grub.cfg || true)

[ "$(sh install.sh boot-logo status)" = off ]

sh install.sh boot-logo on
if [ "${EXPECT_ROLLBACK:-}" = 1 ]; then
  # Where a step fails, everything must be put back as it was.
  [ "$(sh install.sh boot-logo status)" = off ] || fail 'status after a failed start-up logo'
  test ! -e "$grub_cfg" && test ! -e "$theme" && test ! -e "$state"
  [ "$(grep -c 'splash' /boot/grub/grub.cfg || true)" = "$grub_before" ]
  [ "$(cat /etc/plymouth/plymouthd.conf 2>/dev/null || echo NONE)" = "$conf_before" ]
  if [ "$plymouth_before" != installed ] && dpkg-query -W -f='${db:Status-Status}' plymouth 2>/dev/null | grep -qx installed; then
    fail 'plymouth was left installed after a failed start-up logo'
  fi
  echo 'Start-up logo failed safely and nothing was left behind.'
  exit 0
fi
[ "$(sh install.sh boot-logo status)" = on ]
grep -qx 'Theme=ringmeow' /etc/plymouth/plymouthd.conf
for f in ringmeow.plymouth ringmeow.script logo.png prompt.png box.png bullet.png; do test -s "$theme/$f"; done
for f in logo prompt box bullet; do file "$theme/$f.png" | grep -q 'PNG image data'; done
grep -q 'quiet splash' "$grub_cfg"
grep -q 'splash' /boot/grub/grub.cfg
[ "$(grep -c 'splash' /boot/grub/grub.cfg)" -gt "$grub_before" ]
grep -q 'plymouth/themes/ringmeow/logo.png' <<<"$(lsinitramfs "$(newest_initrd)")"
test -e "$state/on"
# Turning it on twice changes nothing.
out=$(sh install.sh boot-logo on)
grep -q 'already on' <<< "$out"
# Refreshing with the same files changes nothing; a changed picture is put back.
helper=$(mktemp)
sed -n '/^boot_logo_helper_text() {$/,/^RINGMEOW_BOOT_LOGO_HELPER$/p' install.sh | sed '1,2d;$d' > "$helper"
[ -z "$(sh "$helper" refresh)" ]
printf 'old' > "$theme/logo.png"
grep -q 'was updated' <<< "$(sh "$helper" refresh)"
file "$theme/logo.png" | grep -q 'PNG image data'
grep -q 'plymouth/themes/ringmeow/logo.png' <<<"$(lsinitramfs "$(newest_initrd)")"
# A system upgrade that removes Plymouth and resets the theme choice and the
# boot setting: refresh puts all of it back.
apt-get remove -y plymouth >/dev/null 2>&1
printf '[Daemon]\nTheme=bgrt\n' > /etc/plymouth/plymouthd.conf
rm -f "$grub_cfg"
update-grub >/dev/null 2>&1
if [ -f "$state/alternative" ]; then
  other=$(update-alternatives --list default.plymouth 2>/dev/null | grep -v '/ringmeow/' | head -n 1 || true)
  if [ -n "$other" ]; then update-alternatives --set default.plymouth "$other" >/dev/null; fi
fi
grep -q 'switched back on' <<< "$(sh "$helper" refresh grub)"
dpkg-query -W -f='${db:Status-Status}' plymouth | grep -qx installed
grep -qx 'Theme=ringmeow' /etc/plymouth/plymouthd.conf
grep -q 'quiet splash' "$grub_cfg"
[ "$(grep -c 'splash' /boot/grub/grub.cfg)" -gt "$grub_before" ]
if [ -f "$state/alternative" ]; then
  [ "$(update-alternatives --query default.plymouth | sed -n 's/^Value: //p')" = "$theme/ringmeow.plymouth" ]
fi
grep -q 'plymouth/themes/ringmeow/logo.png' <<<"$(lsinitramfs "$(newest_initrd)")"
[ -z "$(sh "$helper" refresh grub)" ]
if [ "$plymouth_before" != installed ]; then [ "$(grep -cx plymouth "$state/packages")" = 1 ]; fi
rm -f "$helper"

sh install.sh boot-logo off
[ "$(sh install.sh boot-logo status)" = 'off (turned off by you)' ]
test ! -e "$grub_cfg"
test ! -e "$theme"
[ "$(grep -c 'splash' /boot/grub/grub.cfg || true)" = "$grub_before" ]
[ "$(cat /etc/plymouth/plymouthd.conf 2>/dev/null || echo NONE)" = "$conf_before" ]
if [ "$plymouth_before" != installed ]; then
  if dpkg-query -W -f='${db:Status-Status}' plymouth 2>/dev/null | grep -qx installed; then fail 'plymouth was left installed'; fi
fi
if grep -q 'plymouth/themes/ringmeow' <<<"$(lsinitramfs "$(newest_initrd)")"; then fail 'theme left in initramfs'; fi

# An existing plymouthd.conf keeps its other settings and comes back as it was.
mkdir -p /etc/plymouth
printf '[Daemon]\nTheme=spinner\nShowDelay=3\n' > /etc/plymouth/plymouthd.conf
sh install.sh boot-logo on
grep -qx 'Theme=ringmeow' /etc/plymouth/plymouthd.conf
grep -qx 'ShowDelay=3' /etc/plymouth/plymouthd.conf
if grep -qx 'Theme=spinner' /etc/plymouth/plymouthd.conf; then fail 'old theme line kept'; fi
sh install.sh boot-logo off
[ "$(cat /etc/plymouth/plymouthd.conf)" = "$(printf '[Daemon]\nTheme=spinner\nShowDelay=3')" ]
rm -f /etc/plymouth/plymouthd.conf

# Raspberry Pi: words are added once, and only the added ones are removed.
helper=$(mktemp)
sed -n '/^boot_logo_helper_text() {$/,/^RINGMEOW_BOOT_LOGO_HELPER$/p' install.sh | sed '1,2d;$d' > "$helper"
cmdline=$(mktemp)
original='console=serial0,115200 console=tty1 root=PARTUUID=1234-02 rootfstype=ext4 fsck.repair=yes rootwait quiet'
printf '%s\n' "$original" > "$cmdline"
rm -rf "$state"
sh "$helper" on pi "$cmdline"
[ "$(cat "$cmdline")" = "$original splash plymouth.ignore-serial-consoles" ]
[ "$(wc -l < "$cmdline")" = 1 ]
# An upgrade that rewrites the command line: refresh adds the words again,
# and turning it off still gives back the original line.
printf '%s\n' "$original" > "$cmdline"
grep -q 'switched back on' <<< "$(sh "$helper" refresh pi "$cmdline")"
[ "$(cat "$cmdline")" = "$original splash plymouth.ignore-serial-consoles" ]
[ -z "$(sh "$helper" refresh pi "$cmdline")" ]
# An upgrade that moves the command line (as from /boot to /boot/firmware).
moved=$(mktemp)
printf '%s\n' "$original" > "$moved"
rm -f "$cmdline"
grep -q 'switched back on' <<< "$(sh "$helper" refresh pi "$moved")"
[ "$(cat "$moved")" = "$original splash plymouth.ignore-serial-consoles" ]
sh "$helper" off forget
[ "$(cat "$moved")" = "$original" ]
test ! -e "$state"
rm -f "$moved"
sh "$helper" on pi "$cmdline" 2>/dev/null && fail 'used a command line that is gone'
test ! -e "$state"
printf '%s\n' "$original" > "$cmdline"
sh "$helper" on pi "$cmdline"
sh "$helper" off forget
[ "$(cat "$cmdline")" = "$original" ]
test ! -e "$state"
# A file that is not a kernel command line is left alone.
printf 'not a command line\n' > "$cmdline"
if sh "$helper" on pi "$cmdline"; then fail 'accepted a file that is not a command line'; fi
[ "$(cat "$cmdline")" = 'not a command line' ]
test ! -e "$state"
rm -f "$helper" "$cmdline"
echo 'Boot logo test passed.'
