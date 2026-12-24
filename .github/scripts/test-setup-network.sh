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
  "connection modify"*|"connection up"*) [ ! -e "$STATE/nmcli-fails" ] ;;
esac
EOF
# State files: undo = undo timer pending; change-waiting = change timer
# not gone off yet (SubState waiting; otherwise "running", as systemd shows a
# fired timer whose service stays active); change-state = the change
# service's ActiveState (active when it worked); undo-fails = starting the
# undo fails; change-stop-fails = stopping the change timer fails;
# undo-ran = the undo service has run (timer then shows running);
# undo-fires-on-stop = the undo goes off just as its timer is stopped;
# undo-service = the undo service's ActiveState, when set (e.g. failed);
# show-fails-UNIT = reading UNIT's state fails.
cat > "$work/bin/systemctl" <<'EOF'
#!/bin/sh
echo "systemctl $*" >> "$LOG"
case "$*" in
  "show -p "*) [ ! -e "$STATE/show-fails-$5" ] || exit 1 ;;
esac
case "$*" in
  "is-active --quiet NetworkManager") [ ! -e "$STATE/nonm" ] ;;
  "show -p SubState --value ringmeow-network-undo.timer")
    if [ -e "$STATE/undo-ran" ]; then echo running; elif [ -e "$STATE/undo" ]; then echo waiting; else echo dead; fi ;;
  "show -p ActiveState --value ringmeow-network-undo.service")
    if [ -e "$STATE/undo-service" ]; then cat "$STATE/undo-service"; elif [ -e "$STATE/undo-ran" ]; then echo active; else echo inactive; fi ;;
  "show -p SubState --value ringmeow-network-change.timer") [ -e "$STATE/change-waiting" ] && echo waiting || echo running ;;
  "show -p ActiveState --value ringmeow-network-change.service") cat "$STATE/change-state" 2>/dev/null || echo active ;;
  "stop ringmeow-network-undo.timer") [ ! -e "$STATE/undo-fires-on-stop" ] || touch "$STATE/undo-ran"; rm -f "$STATE/undo" ;;
  "stop ringmeow-network-change.timer")
    [ ! -e "$STATE/change-stop-fails" ] || exit 1
    rm -f "$STATE/change-waiting"; [ "$(cat "$STATE/change-state" 2>/dev/null)" != waiting ] || echo inactive > "$STATE/change-state" ;;
  "stop ringmeow-network-undo.timer ringmeow-network-undo.service") rm -f "$STATE/undo" "$STATE/undo-service" "$STATE/undo-ran" ;;
  "start ringmeow-network-undo.service") [ ! -e "$STATE/undo-fails" ] && touch "$STATE/undo-ran" ;;
  *) : ;;
esac
EOF
cat > "$work/bin/systemd-run" <<'EOF'
#!/bin/sh
echo "systemd-run $*" >> "$LOG"
case "$*" in
  *--unit=ringmeow-network-undo\ *) touch "$STATE/undo" ;;
  *--unit=ringmeow-network-change\ *) [ ! -e "$STATE/change-fails" ] || echo failed > "$STATE/change-state" ;;
esac
EOF
printf '#!/bin/sh\n[ -e "$STATE/container" ] && echo lxc || echo none\n' > "$work/bin/systemd-detect-virt"
printf '#!/bin/sh\n[ -e "$STATE/ping" ]\n' > "$work/bin/ping"
printf '#!/bin/sh\n:\n' > "$work/bin/sleep"
chmod +x "$work/bin/"*
PATH="$work/bin:$PATH"

# The section itself, with run_as_root running commands directly and the
# lock file in the test folder.
{
  echo 'run_as_root() { "$@"; }'
  sed -n '/^# --- network section (menu option 7) ---$/,/^# --- end of network section ---$/p' "$script"
  echo "net_lock=$work/lock"
} > "$work/section.sh"
grep -q '^network_review() {' "$work/section.sh"

run() { # $1 = method, $2 = answers; output in $work/out
  printf '%s\n' "$1" > "$STATE/method"
  rm -f "$STATE/change-state" "$STATE/undo-ran"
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

# The change runs through nmcli and its result is nmcli's: a failed modify
# or up fails the service, and Ringmeow is still restarted.
setter=$(sh -c ". $work/section.sh; printf '%s' \"\$net_set_ipv4\"")
: > "$LOG"; sh -c "$setter" sh uuid-1 manual 192.168.1.50/24 192.168.1.1 '' || fail 'a working change reported failure'
touch "$STATE/nmcli-fails"; : > "$LOG"
if sh -c "$setter" sh uuid-1 manual 192.168.1.50/24 192.168.1.1 ''; then fail 'a failed nmcli change reported success'; fi
rm "$STATE/nmcli-fails"
logged 'systemctl try-restart ringmeow.service'

# Yes in any capitals keeps it; both units are oneshot services.
run auto '1\ny\nYes\n'
has 'Kept. The new network settings stay.'
logged '--property=Type=oneshot --property=RemainAfterExit=yes'

# A change that failed can't be kept: it switches back instead.
touch "$STATE/change-fails"; run auto '1\ny\nyes\n'; rm "$STATE/change-fails"
has 'did not take effect, so they cannot be kept'
logged 'systemctl start ringmeow-network-undo.service'
! grep -qF 'Kept.' "$work/out" || fail 'kept a failed change'

# Switching back while the change is still waiting to start (another session
# choosing No in the five seconds): the change is cancelled before the undo.
rm -f "$STATE/undo-ran"
touch "$STATE/undo" "$STATE/change-waiting"; echo waiting > "$STATE/change-state"
printf 'auto\n' > "$STATE/method"; : > "$LOG"
printf 'n\n0\n' | script -qec "sh -c '. $work/section.sh; network_review'" /dev/null > "$work/out" 2>&1 || true
logged 'systemctl stop ringmeow-network-change.timer'
[ "$(grep -n 'stop ringmeow-network-change.timer' "$LOG" | head -n 1 | cut -d: -f1)" -lt "$(grep -n 'start ringmeow-network-undo.service' "$LOG" | cut -d: -f1)" ] ||
  fail 'the pending change must be cancelled before the undo'
has 'Switched back to the old network settings.'
rm -f "$STATE/change-waiting" "$STATE/change-state"

# A change still running is waited for, and never undone underneath it.
rm -f "$STATE/undo-ran"; touch "$STATE/undo"; : > "$LOG"
sh -c ". $work/section.sh; net_change_state() { echo activating; }; net_keep no" > "$work/out" 2>&1 || true
has 'The change is still being made'
notlogged 'start ringmeow-network-undo.service'
[ -e "$STATE/undo" ] || fail 'the undo timer must stay while the change runs'

# A failed undo keeps its timer, so it tries again by itself, and says so.
touch "$STATE/undo-fails"; run auto '1\ny\nno\n'; rm "$STATE/undo-fails"
has 'Could not switch back just now'
! grep -qF 'Switched back' "$work/out" || fail 'claimed to switch back after a failed undo'
[ -e "$STATE/undo" ] || fail 'the undo timer was stopped after a failed undo'
rm -f "$STATE/undo"

# Keeping a change that worked, while systemd still shows its fired timer as
# active (running): kept at once, never undone.
touch "$STATE/undo"; : > "$LOG"
sh -c ". $work/section.sh; net_keep yes" > "$work/out" 2>&1 || true
has 'Kept. The new network settings stay.'
notlogged 'start ringmeow-network-undo.service'
[ ! -e "$STATE/undo" ] || fail 'the undo timer is still set after keeping'

# If the waiting change can't be cancelled, nothing claims success and the
# automatic undo stays armed.
rm -f "$STATE/undo-ran"
touch "$STATE/undo" "$STATE/change-waiting" "$STATE/change-stop-fails"; echo waiting > "$STATE/change-state"; : > "$LOG"
sh -c ". $work/section.sh; net_keep no" > "$work/out" 2>&1 || true
has 'Could not cancel the change that is about to be made.'
! grep -qF 'Switched back' "$work/out" || fail 'claimed to switch back with the change still waiting'
notlogged 'start ringmeow-network-undo.service'
notlogged 'stop ringmeow-network-undo.timer'
[ -e "$STATE/undo" ] || fail 'the automatic undo was disarmed'
rm -f "$STATE/undo" "$STATE/change-waiting" "$STATE/change-stop-fails" "$STATE/change-state"

# Cancelling can't be confirmed (stopping the change timer and reading it
# both fail): nothing claims success and the automatic undo stays armed.
touch "$STATE/undo" "$STATE/change-stop-fails" "$STATE/show-fails-ringmeow-network-change.timer"; echo inactive > "$STATE/change-state"; : > "$LOG"
if sh -c ". $work/section.sh; net_keep no" > "$work/out" 2>&1; then fail 'unconfirmed cancel returned success'; fi
has 'Could not cancel the change'
! grep -qF 'Switched back' "$work/out" || fail 'claimed to switch back with the cancel unconfirmed'
notlogged 'start ringmeow-network-undo.service'
notlogged 'stop ringmeow-network-undo.timer'
[ -e "$STATE/undo" ] || fail 'the automatic undo was disarmed'
rm -f "$STATE/change-stop-fails" "$STATE/show-fails-ringmeow-network-change.timer"

# The change service's state can't be read: the undo stays armed.
: > "$LOG"; touch "$STATE/show-fails-ringmeow-network-change.service"
if sh -c ". $work/section.sh; net_keep no" > "$work/out" 2>&1; then fail 'unreadable change returned success'; fi
has 'Could not check the change.'
notlogged 'start ringmeow-network-undo.service'
[ -e "$STATE/undo" ] || fail 'the automatic undo was disarmed'
rm -f "$STATE/show-fails-ringmeow-network-change.service" "$STATE/change-state"

# The automatic undo has already run (its timer still shows active/running):
# Yes does not claim the new settings were kept.
touch "$STATE/undo" "$STATE/undo-ran"; echo active > "$STATE/change-state"; : > "$LOG"
if sh -c ". $work/section.sh; net_keep yes" > "$work/out" 2>&1; then fail 'kept after the undo ran'; fi
has 'Too late: the old network settings have already come back.'
! grep -qF 'Kept.' "$work/out" || fail 'said Kept after the undo ran'
rm -f "$STATE/undo-ran"

# The undo goes off just as Yes stops its timer: not reported as kept.
touch "$STATE/undo" "$STATE/undo-fires-on-stop"; : > "$LOG"
if sh -c ". $work/section.sh; net_keep yes" > "$work/out" 2>&1; then fail 'kept although the undo went off'; fi
has 'Too late: the automatic undo has just put the old network settings back.'
! grep -qF 'Kept.' "$work/out" || fail 'said Kept although the undo went off'
rm -f "$STATE/undo" "$STATE/undo-ran" "$STATE/undo-fires-on-stop"

# The undo's state can't be read: nothing is stopped or claimed.
touch "$STATE/undo" "$STATE/show-fails-ringmeow-network-undo.timer"; : > "$LOG"
if sh -c ". $work/section.sh; net_keep yes" > "$work/out" 2>&1; then fail 'kept with the undo unreadable'; fi
has 'Could not check the automatic undo'
notlogged 'stop ringmeow-network-undo.timer'
rm -f "$STATE/undo" "$STATE/show-fails-ringmeow-network-undo.timer" "$STATE/change-state"

# An undo that is waiting but can't be read: the menu offers no change and
# never stops or replaces it.
touch "$STATE/undo" "$STATE/show-fails-ringmeow-network-undo.timer"
run auto '1\ny\nyes\n'
has 'Could not check the network change from before.'
has 'No network settings have been changed.'
notlogged 'stop ringmeow-network-undo.timer'
notlogged 'systemd-run'
! grep -qF '1) Make this IP address static' "$work/out" || fail 'offered a change with the undo unreadable'
# net_apply itself refuses too, before stopping anything.
: > "$LOG"
if sh -c ". $work/section.sh; net_uuid=uuid-1 net_method=auto; net_apply manual 192.168.1.50/24 192.168.1.1 ''" > "$work/out" 2>&1; then fail 'net_apply replaced an unreadable undo'; fi
has 'A network change from before is not finished'
notlogged 'systemctl stop'
rm -f "$STATE/show-fails-ringmeow-network-undo.timer"
: > "$LOG"
if sh -c ". $work/section.sh; net_uuid=uuid-1 net_method=auto; net_apply manual 192.168.1.50/24 192.168.1.1 ''" > "$work/out" 2>&1; then fail 'net_apply replaced a pending undo'; fi
notlogged 'systemctl stop'
rm -f "$STATE/undo"

# A failed undo is never reported as having put the old settings back.
echo failed > "$STATE/undo-service"; touch "$STATE/undo"; : > "$LOG"
if sh -c ". $work/section.sh; net_keep yes" > "$work/out" 2>&1; then fail 'kept with a failed undo'; fi
has 'could not put the old network settings back'
! grep -qF 'have already come back' "$work/out" || fail 'said the old settings came back after a failed undo'
# Undo still running: says so, and blocks new changes.
echo activating > "$STATE/undo-service"; : > "$LOG"
if sh -c ". $work/section.sh; net_keep yes" > "$work/out" 2>&1; then fail 'kept while the undo runs'; fi
has 'putting the old network settings back right now'
run auto '1\ny\nyes\n'
has 'No new change can be made until it has finished.'
notlogged 'systemd-run'
# The menu offers to try a failed undo again, or to leave things as they are.
echo failed > "$STATE/undo-service"
run auto '\n'
has 'Try again now to put the old network settings back?'
logged 'systemctl start ringmeow-network-undo.service'
run auto 'n\ny\n'
has 'Are you sure?'
has 'The network settings stay as they are now.'
logged 'systemctl reset-failed ringmeow-network-undo.service'
notlogged 'start ringmeow-network-undo.service'
rm -f "$STATE/undo-service" "$STATE/undo" "$STATE/undo-ran"

# After a failed manual switch back, with the automatic undo still waiting,
# re-entering the menu never gives up recovery without a clear, confirmed No.
retry_state() { touch "$STATE/undo"; echo failed > "$STATE/undo-service"; }
retry_state; run auto ''
has 'Nothing was changed. The automatic undo is left as it is.'
notlogged 'systemctl stop ringmeow-network-undo'; notlogged 'reset-failed'
retry_state; run auto 'yess\n'
has 'Please type y or n'
has 'Nothing was changed. The automatic undo is left as it is.'
notlogged 'systemctl stop ringmeow-network-undo'; notlogged 'reset-failed'
[ -e "$STATE/undo" ] || fail 'a typo disarmed the automatic undo'
retry_state; run auto 'yess\nYes\n'
logged 'systemctl start ringmeow-network-undo.service'
retry_state; touch "$STATE/undo-fails"; run auto '\n'; rm "$STATE/undo-fails"
logged 'systemctl start ringmeow-network-undo.service'
has 'Could not switch back just now'
[ -e "$STATE/undo" ] || fail 'a failed retry disarmed the automatic undo'
retry_state; run auto 'no\n\n'
has 'Nothing was changed. The automatic undo is left as it is.'
notlogged 'systemctl stop ringmeow-network-undo'
retry_state; run auto 'No\nyes\n'
logged 'systemctl stop ringmeow-network-undo.timer ringmeow-network-undo.service'
rm -f "$STATE/undo-service" "$STATE/undo" "$STATE/undo-ran"

# One session at a time.
if command -v flock >/dev/null 2>&1; then
  exec 8>>"$work/lock"; flock -n 8
  run auto '1\ny\nyes\n'
  has 'Another session is using this section right now.'
  notlogged 'systemd-run'
  exec 8>&-
else
  echo 'flock not found: the one-session test was skipped.' >&2
fi

echo 'Network section tests passed.'
