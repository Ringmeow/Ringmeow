#!/bin/bash
# Runs inside a Debian 12 container with a kernel installed: checks that
# Debian's initramfs builder (also used by Raspberry Pi OS) picks up the
# Ringmeow theme chosen in plymouthd.conf, using the Raspberry Pi method on a
# copy of a command line, and that turning it off takes it out again.
set -euo pipefail
trap 'echo "FAIL at line $LINENO: $BASH_COMMAND" >&2' ERR
export LC_ALL=C DEBIAN_FRONTEND=noninteractive
case "$(dpkg --print-architecture)" in amd64) kernel=linux-image-amd64 ;; arm64) kernel=linux-image-arm64 ;; esac
apt-get -o Acquire::Retries=3 update >/dev/null
apt-get install -y --no-install-recommends "$kernel" initramfs-tools file >/dev/null
mkdir -p /boot/firmware
printf 'auto_initramfs=1\n' > /boot/firmware/config.txt
printf 'console=tty1 root=PARTUUID=1234-02 rootwait\n' > /boot/firmware/cmdline.txt
initrd=$(find /boot -maxdepth 1 -name 'initrd.img-*' | head -n 1)
test -s "$initrd"
helper=$(mktemp)
sed -n '/^boot_logo_helper_text() {$/,/^RINGMEOW_BOOT_LOGO_HELPER$/p' install.sh | sed '1,2d;$d' > "$helper"
sh "$helper" on pi /boot/firmware/cmdline.txt
grep -q ' quiet splash plymouth.ignore-serial-consoles$' /boot/firmware/cmdline.txt
[ "$(plymouth-set-default-theme)" = ringmeow ]
listing=$(lsinitramfs "$initrd")
grep -q 'plymouth/themes/ringmeow/logo.png' <<<"$listing"
grep -q 'plymouth/script.so' <<<"$listing"
# A system upgrade that rewrites the command line and the theme choice:
# refresh puts both back and the start-up files hold the logo again.
printf 'console=tty1 root=PARTUUID=1234-02 rootwait\n' > /boot/firmware/cmdline.txt
printf '[Daemon]\nTheme=text\n' > /etc/plymouth/plymouthd.conf
update-initramfs -u -k all >/dev/null 2>&1
grep -q 'switched back on' <<<"$(sh "$helper" refresh pi /boot/firmware/cmdline.txt)"
grep -q ' quiet splash plymouth.ignore-serial-consoles$' /boot/firmware/cmdline.txt
[ "$(plymouth-set-default-theme)" = ringmeow ]
listing=$(lsinitramfs "$initrd")
grep -q 'plymouth/themes/ringmeow/logo.png' <<<"$listing"
sh "$helper" off forget
[ "$(cat /boot/firmware/cmdline.txt)" = 'console=tty1 root=PARTUUID=1234-02 rootwait' ]
if dpkg-query -W -f='${db:Status-Status}' plymouth 2>/dev/null | grep -qx installed; then echo 'FAIL: plymouth left installed' >&2; exit 1; fi
listing=$(lsinitramfs "$initrd")
if grep -q 'plymouth/themes/ringmeow' <<<"$listing"; then echo 'FAIL: theme left in initramfs' >&2; exit 1; fi
echo 'Debian start-up logo test passed.'
