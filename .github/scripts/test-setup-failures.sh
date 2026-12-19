#!/bin/sh
# shellcheck disable=SC2034 # rc and out are read inside the checks (eval)
# Failure paths of the setup script's start-up logo helper and nightly check,
# in a throw-away folder with stand-in system commands. Needs no root and
# changes nothing outside the folder it makes.
#   - Turning the logo off keeps its backups until everything is put back,
#     says so, and a second try finishes the job.
#   - The nightly check never says "purrrrfect" without a setup record, and
#     reports when it cannot save.
set -eu
script=${1:-install.sh}
root=$(mktemp -d)
trap 'rm -rf "$root"' EXIT
bin=$root/bin
mkdir -p "$bin" "$root/var/lib" "$root/etc/default/grub.d" "$root/etc/plymouth" "$root/usr/share/plymouth/themes"

# Stand-in system commands. update-grub and update-initramfs fail while a
# flag file exists.
cat > "$bin/update-grub" <<EOF
#!/bin/sh
[ ! -e "$root/fail-grub" ]
EOF
cat > "$bin/update-initramfs" <<EOF
#!/bin/sh
[ ! -e "$root/fail-initramfs" ]
EOF
cat > "$bin/dpkg-query" <<'EOF'
#!/bin/sh
printf installed
EOF
for c in apt-get systemctl; do printf '#!/bin/sh\nexit 0\n' > "$bin/$c"; done
cat > "$bin/update-alternatives" <<EOF
#!/bin/sh
[ "\$1" = --set ] && [ -e "$root/fail-alt" ] && exit 1
[ "\$1" = --query ] && [ -e "$root/stuck-alt" ] && echo "Alternative: $root/usr/share/plymouth/themes/ringmeow/ringmeow.plymouth"
exit 0
EOF
printf '#!/bin/sh\nexit 1\n' > "$bin/ufw"
printf '#!/bin/sh\nexit 1\n' > "$bin/fail2ban-client"
chmod +x "$bin"/*

# Point a script's fixed paths at the throw-away folder.
relocate() {
  sed -e "s#^PATH=.*#PATH=$bin:/usr/bin:/bin#" \
      -e "s#/var/lib/ringmeow#$root/var/lib/ringmeow#g" \
      -e "s#/usr/local/lib/ringmeow-setup#$root/lib#g" \
      -e "s#/usr/share/plymouth#$root/usr/share/plymouth#g" \
      -e "s#/etc/default/grub.d#$root/etc/default/grub.d#g" \
      -e "s#/etc/plymouth#$root/etc/plymouth#g" \
      -e "s#/boot/firmware/config.txt /boot/config.txt#$root/config.txt#" \
      -e "s#/boot/firmware/cmdline.txt /boot/cmdline.txt#$root/firmware/cmdline.txt $root/boot/cmdline.txt#" \
      -e 's#^\[ "$(id -u)" -eq 0 \].*#:#'
}
sed -n "/^  cat <<'RINGMEOW_BOOT_LOGO_HELPER'/,/^RINGMEOW_BOOT_LOGO_HELPER/p" "$script" | sed '1d;$d' | relocate > "$root/helper"
sed -n "/^  cat <<'RINGMEOW_NIGHTLY'/,/^RINGMEOW_NIGHTLY/p" "$script" | sed '1d;$d' | relocate > "$root/nightly"
state=$root/var/lib/ringmeow-boot-logo
grub_cfg=$root/etc/default/grub.d/ringmeow-boot-logo.cfg
fails=0
check() { if eval "$2"; then echo "ok   $1"; else echo "FAIL $1"; fails=$((fails + 1)); fi; }

# --- GRUB computer: update-grub fails while turning the logo off ------------
mkdir -p "$state" && echo grub > "$state/method" && : > "$state/on"
echo 'GRUB_CMDLINE_LINUX_DEFAULT="quiet splash"' > "$grub_cfg"
: > "$root/fail-grub"
if sh "$root/helper" off remember > "$root/out" 2>&1; then rc=0; else rc=$?; fi
check 'off reports failure when GRUB cannot be updated' '[ "$rc" -ne 0 ]'
check 'backups are kept' '[ -f "$state/method" ] && [ -f "$state/restore-failed" ] && [ -f "$state/grub-pending" ]'
check 'it says the copies are kept' 'grep -q "copies from before are kept" "$root/out"'
check 'it does not claim everything was put back' '! grep -q "nothing was changed" "$root/out"'
check 'refresh leaves an unfinished removal alone' 'sh "$root/helper" refresh grub > /dev/null 2>&1 && [ ! -f "$grub_cfg" ]'
rm -f "$root/fail-grub"
check 'a second try finishes' 'sh "$root/helper" off remember > "$root/out" 2>&1'
check 'then the backups are gone and "off" is remembered' '[ ! -f "$state/method" ] && [ ! -f "$state/restore-failed" ] && [ -f "$state/off" ]'
rm -rf "$state"

# --- Raspberry Pi: the command line cannot be written back ------------------
cmdline=$root/cmdline.txt
echo 'console=tty1 quiet splash plymouth.ignore-serial-consoles' > "$cmdline"   # no root=, so writing is refused
mkdir -p "$state" && echo pi > "$state/method" && : > "$state/on"
echo "$cmdline" > "$state/cmdline-file" && echo ' quiet splash plymouth.ignore-serial-consoles' > "$state/added-words"
echo 'console=tty1' > "$state/cmdline.txt"
if sh "$root/helper" off forget > "$root/out" 2>&1; then rc=0; else rc=$?; fi
check 'Pi: off reports failure' '[ "$rc" -ne 0 ]'
check 'Pi: the copy it points to still exists' 'grep -q "kept in $state/cmdline.txt" "$root/out" && [ -f "$state/cmdline.txt" ]'
check 'Pi: turning on again first retries, and refuses while it cannot finish' '! sh "$root/helper" on pi "$cmdline" > "$root/out" 2>&1 && grep -q "has not finished" "$root/out" && [ -f "$state/cmdline.txt" ] && [ "$(cat "$state/cmdline.txt")" = console=tty1 ]'
rm -rf "$state"

# --- Raspberry Pi: the command line moved (firmware update) or is missing -----
mkdir -p "$state" && echo pi > "$state/method" && : > "$state/on"
echo "$root/boot/cmdline.txt" > "$state/cmdline-file" && echo ' quiet splash' > "$state/added-words"
echo 'console=tty1 root=/dev/mmcblk0p2' > "$state/cmdline.txt"
check 'Pi: a missing command line is reported and the copy kept' '! sh "$root/helper" off forget > "$root/out" 2>&1 && grep -q "Could not find the kernel command line" "$root/out" && [ -f "$state/cmdline.txt" ]'
mkdir -p "$root/firmware" && echo 'console=tty1 root=/dev/mmcblk0p2 quiet splash' > "$root/firmware/cmdline.txt"
check 'Pi: a command line moved to /boot/firmware is found and restored' 'sh "$root/helper" off forget > /dev/null 2>&1 && [ "$(cat "$root/firmware/cmdline.txt")" = "console=tty1 root=/dev/mmcblk0p2" ] && [ ! -d "$state" ]'

# --- The start-up theme from before cannot be chosen again --------------------
mkdir -p "$state" && echo grub > "$state/method" && : > "$state/on" && : > "$state/alternative"
: > "$root/old.plymouth" && echo "$root/old.plymouth" > "$state/alternative-before"
: > "$root/fail-alt"
check 'theme choice failure keeps the backups' '! sh "$root/helper" off forget > "$root/out" 2>&1 && grep -q "start-up theme from before" "$root/out" && [ -f "$state/alternative-before" ]'
rm -f "$root/fail-alt"
check 'and a second try finishes' 'sh "$root/helper" off forget > /dev/null 2>&1 && [ ! -d "$state" ]'

# --- The Ringmeow theme cannot be removed from the theme choices ------------
mkdir -p "$state" && echo grub > "$state/method" && : > "$state/on" && : > "$state/alternative"
: > "$root/stuck-alt"
check 'a theme entry that stays listed keeps the backups' '! sh "$root/helper" off forget > "$root/out" 2>&1 && grep -q "from the theme choices" "$root/out" && [ -f "$state/alternative" ]'
rm -f "$root/stuck-alt"
check 'and a second try finishes' 'sh "$root/helper" off forget > /dev/null 2>&1 && [ ! -d "$state" ]'

# --- Initramfs rebuild fails while turning off -------------------------------
echo 'auto_initramfs=1' > "$root/config.txt"
mkdir -p "$state" && echo grub > "$state/method" && : > "$state/on"
: > "$root/fail-initramfs"
check 'initramfs failure is reported, not ignored' '! sh "$root/helper" off forget > /dev/null 2>&1 && [ -f "$state/restore-failed" ]'
rm -f "$root/fail-initramfs"
check 'and a second try finishes' 'sh "$root/helper" off forget > /dev/null 2>&1 && [ ! -d "$state" ]'

# --- Nightly check ------------------------------------------------------------
dir=$root/var/lib/ringmeow-setup
out=$(sh "$root/nightly" check 2>&1 || :)
check 'nightly: no setup record is not purrfect' 'grep -qx "result=attention" "$dir/nightly" && printf "%s" "$out" | grep -q "missing or incomplete"'
check 'nightly: record saves' 'sh "$root/nightly" record && grep -q "^service=" "$dir/expected" && grep -qx "firewall=off" "$dir/expected"'
check 'nightly: with a record and nothing switched off, purrfect' 'sh "$root/nightly" check > /dev/null && grep -qx "result=purrfect" "$dir/nightly"'
printf 'service=on\n' > "$dir/expected"
check 'nightly: an incomplete record is not purrfect' 'sh "$root/nightly" check > /dev/null; grep -qx "result=attention" "$dir/nightly" && grep -q "missing or incomplete" "$dir/nightly"'
printf 'firewall=on\nfail2ban=off\nupdates=off\nservice=maybe\n' > "$dir/expected"
check 'nightly: a record with a bad value is not purrfect' 'sh "$root/nightly" check > /dev/null; grep -qx "result=attention" "$dir/nightly"'
sh "$root/nightly" record
mkdir -p "$state" && : > "$state/restore-failed"
check 'nightly: an unfinished logo removal is reported' 'sh "$root/nightly" check > /dev/null; grep -q "^problem=Turning the start-up logo off did not finish" "$dir/nightly"'
rm -rf "$state" "$dir" && : > "$dir"   # a file where the folder should be: nothing can be saved
check 'nightly: record reports a failed save' '! sh "$root/nightly" record 2> /dev/null'
check 'nightly: check reports a failed save' '! sh "$root/nightly" check > /dev/null 2>&1'

[ "$fails" -eq 0 ] || { echo "$fails failed"; exit 1; }
echo 'All failure-path tests passed.'
