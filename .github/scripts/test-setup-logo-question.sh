#!/bin/sh
# Tests the setup assistant's start-up logo question (setup and main menu
# option 12) with stand-in commands, so nothing on the computer changes.
# Usage: sh this install.sh
set -eu
script=$(realpath "$1")
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
{
  sed -n '/^express=no$/,/^}$/p' "$script"
  sed -n '/^boot_logo_explain() {$/,/^}$/p' "$script"
  sed -n '/^ask_yes_no() {$/,/^}$/p' "$script"
  sed -n '/^add_boot_logo() {$/,/^}$/p' "$script"
  sed -n '/^boot_logo_menu() {$/,/^}$/p' "$script"
  cat <<STUBS
boot_logo_state=$work/state
run_as_root() { "\$@"; }
boot_logo_method() { echo grub; }
boot_logo_run() { echo "RUN \$*"; }
boot_logo_turn_on() { echo TURNED_ON; mkdir -p "\$boot_logo_state"; : > "\$boot_logo_state/on"; }
STUBS
} > "$work/f.sh"
for name in add_boot_logo ask_yes_no boot_logo_explain boot_logo_menu; do
  grep -q "^$name() {" "$work/f.sh" || { echo "FAIL: $name not found" >&2; exit 1; }
done
fail() { printf 'FAIL: %s\n' "$1" >&2; cat "$work/out" >&2; exit 1; }
run() { # $1 = function and settings, $2 = answers
  printf '%b' "$2" | sh -c ". $work/f.sh; $1" > "$work/out" 2>&1 || true
}
has() { grep -qF -- "$1" "$work/out" || fail "output lacks: $1"; }
lacks() { ! grep -qF -- "$1" "$work/out" || fail "output has: $1"; }
fresh() { rm -rf "$work/state"; }

fresh; run add_boot_logo 'Yes\n'
has 'installs Plymouth'; has 'small extra GRUB settings file'; has 'TURNED_ON'
[ ! -e "$work/state/off" ] || fail 'Yes was remembered as No'
fresh; run add_boot_logo '\n'
has 'TURNED_ON'
fresh; run add_boot_logo 'maybe\nY\n'
has 'Please type y or n'; has 'TURNED_ON'
[ ! -e "$work/state/off" ] || fail 'an unknown answer was remembered as No'
fresh; run add_boot_logo 'NO\n'
has 'The start-up logo was not added.'; lacks 'TURNED_ON'
[ -e "$work/state/off" ] || fail 'No was not remembered'
run add_boot_logo 'y\n'
lacks 'Show the Ringmeow logo'; lacks 'TURNED_ON'
fresh; run 'express=yes; add_boot_logo' ''
has '[Y/n] yes'; has 'TURNED_ON'
fresh; run boot_logo_menu 'Yes\n'
has 'installs Plymouth'; has 'TURNED_ON'
run boot_logo_menu 'Yes\n'
has 'RUN off remember'
fresh; mkdir -p "$work/state"; : > "$work/state/on"; run boot_logo_menu '\n'
lacks 'RUN off'
echo 'Start-up logo question tests passed.'
