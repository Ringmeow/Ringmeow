#!/bin/sh
# Tests the setup assistant's network section (menu option 7) with stand-in
# commands, so no real network setting is touched. Usage: sh this install.sh
set -eu
script=$(realpath "$1")
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin" "$work/state"
export LOG="$work/log" STATE="$work/state"

cat > "$work/bin/ip" <<'EOF'
#!/bin/sh
case "$*" in
  "-4 route show default") [ -e "$STATE/nonet" ] || echo "default via 192.168.1.1 dev eth0 proto dhcp metric 100" ;;
  "-4 -o address show dev eth0 scope global") echo "2: eth0    inet 192.168.1.50/24 brd 192.168.1.255 scope global dynamic eth0" ;;
  *) : ;;
esac
EOF
cat > "$work/bin/nmcli" <<'EOF'
#!/bin/sh
echo "nmcli $*" >> "$LOG"
case "$*" in
  "-g GENERAL.CON-UUID device show eth0") echo "uuid-1" ;;
  "-g ipv4.method connection show uuid-1") cat "$STATE/method" ;;
  "-g IP4.DNS device show eth0") echo "192.168.1.1 | 1.1.1.1" ;;
  "-g ipv4.addresses connection show uuid-1") [ "$(cat "$STATE/method")" = manual ] && echo "192.168.1.50/24" || : ;;
  "-g ipv4.gateway connection show uuid-1") [ "$(cat "$STATE/method")" = manual ] && echo "192.168.1.1" || : ;;
  "-g ipv4.dns connection show uuid-1") : ;;
esac
EOF
cat > "$work/bin/systemctl" <<'EOF'
#!/bin/sh
echo "systemctl $*" >> "$LOG"
case "$*" in
  "is-active --quiet NetworkManager") [ ! -e "$STATE/nonm" ] ;;
  "is-active --quiet ringmeow-network-undo.timer") [ -e "$STATE/undo" ] ;;
  "stop ringmeow-network-undo.timer") rm -f "$STATE/undo" ;;
  *) : ;;
esac
EOF
cat > "$work/bin/systemd-run" <<'EOF'
#!/bin/sh
echo "systemd-run $*" >> "$LOG"
case "$*" in *--unit=ringmeow-network-undo\ *) touch "$STATE/undo" ;; esac
EOF
printf '#!/bin/sh\n[ -e "$STATE/container" ] && echo lxc || echo none\n' > "$work/bin/systemd-detect-virt"
printf '#!/bin/sh\n[ -e "$STATE/ping" ]\n' > "$work/bin/ping"
printf '#!/bin/sh\n:\n' > "$work/bin/sleep"
chmod +x "$work/bin/"*
PATH="$work/bin:$PATH"

# The section itself, with run_as_root running commands directly.
{
  echo 'run_as_root() { "$@"; }'
  sed -n '/^# --- network section (menu option 7) ---$/,/^# --- end of network section ---$/p' "$script"
} > "$work/section.sh"
grep -q '^network_review() {' "$work/section.sh"

run() { # $1 = method, $2 = answers; output in $work/out
  printf '%s\n' "$1" > "$STATE/method"
  : > "$LOG"
  printf '%b' "$2" | script -qec "sh -c '. $work/section.sh; network_review'" /dev/null > "$work/out" 2>&1 || true
}
fail() { printf 'FAIL: %s\n' "$1" >&2; cat "$work/out" >&2; cat "$LOG" >&2; exit 1; }
has() { grep -qF -- "$1" "$work/out" || fail "output lacks: $1"; }
logged() { grep -qF -- "$1" "$LOG" || fail "not run: $1"; }
notlogged() { ! grep -qF -- "$1" "$LOG" || fail "should not run: $1"; }

# Shows the details; Back changes nothing.
run auto '0\n'
has 'IP address:  192.168.1.50 (on eth0, automatic (DHCP)'
has 'Router:      192.168.1.1'
has 'DNS servers: 192.168.1.1 1.1.1.1'
has '1) Make this IP address static (keep 192.168.1.50)'
has 'No network settings have been changed.'
notlogged 'systemd-run'

# Make static and keep: undo set up first with the old (automatic) settings, then the change.
run auto '1\ny\nyes\n'
logged 'systemd-run --quiet --unit=ringmeow-network-undo --on-active=150'
grep -F 'systemd-run --quiet --unit=ringmeow-network-undo' "$LOG" | grep -qF 'sh uuid-1 auto' || fail 'undo does not restore automatic'
logged 'sh uuid-1 manual 192.168.1.50/24 192.168.1.1 192.168.1.1,1.1.1.1'
[ "$(grep -n 'network-undo --on' "$LOG" | cut -d: -f1)" -lt "$(grep -n 'network-change --on' "$LOG" | cut -d: -f1)" ] || fail 'undo must come before the change'
has 'Kept. The new network settings stay.'
[ ! -e "$STATE/undo" ] || fail 'undo timer still active after keeping'

# Make static, then not kept: switches back now.
run auto '1\ny\nno\n'
logged 'systemctl start ringmeow-network-undo.service'
has 'Switched back to the old network settings.'

# Change to a new IP address: checks, phone reminders, then the change with the same prefix.
run manual '2\n10.0.0.5\n'
has 'Use an IP address in your home network (192.168.1.0/24)'
notlogged 'systemd-run'
run manual '2\n192.168.1.1\n'
has "That is your router's IP address."
run manual '2\n192.168.1.255\n'
has 'reserved for the network itself'
run manual '2\nnot-an-ip\n'
has 'That is not an IPv4 address.'
touch "$STATE/ping"; run manual '2\n192.168.1.60\n'; rm "$STATE/ping"
has 'Another device already answers at 192.168.1.60.'
notlogged 'systemd-run'
run manual '2\n192.168.1.60\nn\n'
has 'On every phone or adaptor, change the Server to 192.168.1.60.'
has 'Additional SIP device IP addresses'
has 'No network settings have been changed.'
notlogged 'systemd-run'
run manual '2\n192.168.1.60\ny\nyes\n'
logged 'sh uuid-1 manual 192.168.1.60/24 192.168.1.1'
grep -F 'unit=ringmeow-network-undo' "$LOG" | grep -qF 'sh uuid-1 manual 192.168.1.50/24 192.168.1.1' || fail 'undo does not restore the old static IP address'
has 'Kept.'

# Back to automatic, only offered when static.
run manual '3\ny\nyes\n'
has '3) Go back to automatic (DHCP)'
logged "sh uuid-1 auto   "
run auto '3\n'
has 'It is already automatic.'

# A pending change from an earlier session can be kept, or switched back.
touch "$STATE/undo"; run auto 'y\n0\n'
has 'They switch back by themselves'
has 'Kept.'
touch "$STATE/undo"; run auto 'n\n0\n'
logged 'systemctl start ringmeow-network-undo.service'

# Without NetworkManager, in a container, or without a network: details and advice only.
touch "$STATE/nonm"; run auto ''; rm "$STATE/nonm"
has 'reserve this IP address in your router'
notlogged 'systemd-run'
! grep -qF '2) Change to a different IP address' "$work/out" || fail 'offered a change without NetworkManager'
touch "$STATE/container"; run auto ''; rm "$STATE/container"
has 'For Proxmox LXC, Docker or WSL'
touch "$STATE/nonet"; run auto ''; rm "$STATE/nonet"
has 'no IPv4 address on a network right now'

echo 'Network section tests passed.'
