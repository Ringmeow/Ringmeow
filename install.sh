#!/bin/sh
set -eu

download_dir=
cleanup() {
  # This private staging directory is created by this process. User-supplied
  # packages and the invoking script are never owned by the cleanup routine.
  if [ -n "$download_dir" ]; then
    rm -f -- "$download_dir/Ringmeow.deb" "$download_dir/bundle.json" "$download_dir/gh" "$download_dir/gh.tar.gz"
    rmdir -- "$download_dir" || :
  fi
}

verify_release() {
  verifier=/usr/lib/ringmeow/$architecture/gh
  if [ ! -x "$verifier" ]; then
    case "$architecture" in
      amd64) digest=1bbab1a7006c882dcfb729ea48dd592958b0a681b38da26692018f941955266d ;;
      arm64) digest=b661012cb007e5bb27ddc95946c1a4280d266f93af0c99cae7623b7480b72024 ;;
    esac
    verifier="$download_dir/gh"
    archive=gh_2.106.1_linux_$architecture
    curl -q --proto '=https' --proto-redir '=https' -fsSL --retry 3 --max-time 120 \
      "https://github.com/cli/cli/releases/download/v2.106.1/$archive.tar.gz" -o "$download_dir/gh.tar.gz"
    printf '%s  %s\n' "$digest" "$download_dir/gh.tar.gz" | sha256sum -c -
    tar -xzOf "$download_dir/gh.tar.gz" "$archive/bin/gh" > "$verifier"
    chmod 0700 "$verifier"
  fi
  if verification_output=$(GH_PROMPT_DISABLED=1 "$verifier" attestation verify "$package" --bundle "$download_dir/bundle.json" \
    --repo Ringmeow/Ringmeow --source-ref refs/heads/main --deny-self-hosted-runners \
    --cert-identity https://github.com/Ringmeow/Ringmeow/.github/workflows/unix-installers.yml@refs/heads/main 2>&1); then
    printf 'Checking package authenticity... PASSED\n'
  else
    printf 'Checking package authenticity... FAILED\n%s\n' "$verification_output" >&2
    exit 1
  fi
  test "$(dpkg-deb -f "$package" Version)" = "${tag#v}"
  test "$(dpkg-deb -f "$package" Architecture)" = all
  test "$(dpkg-deb -f "$package" Package)" = ringmeow
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

# The setup script's own version: shown in the menu, saved when setup
# installs or repairs, and reported by health diagnostics.
setup_version=2026.12.24.3
setup_record=/var/lib/ringmeow-setup/version

# Reads an answer into the variable named $1. Express setup answers by itself
# with $2 (the recommended answer) and shows it, so the screen reads the same.
express=no
read_answer() {
  if [ "$express" = yes ]; then
    eval "$1=\$2"
    printf '%s\n' "$2"
    return 0
  fi
  IFS= read -r "$1"
}

usage() {
  printf 'Usage: %s install [PACKAGE.deb] | uninstall [--backup FILE | --purge] | backup FILE | restore FILE [SIP_IP|--local-only] [--available-ports] | security-check | boot-logo on|off|status | antivirus on|status|report|scan quick|full|schedule on|off|realtime on|off|update|quarantine ...|remove\n' "$0" >&2
  exit 2
}

run_as_root() {
  if [ "$(id -u)" -eq 0 ]; then
    "$@"
  else
    sudo "$@"
  fi
}

check_ufw() {
  installed=$(dpkg-query -W -f='${db:Status-Status}' ufw 2>/dev/null || true)
  if [ "$installed" != installed ]; then
    printf '\nUFW is a firewall. It blocks incoming connections you have not allowed.\n'
    printf 'Ringmeow manages rules for its Dashboard and approved SIP devices.\n'
    printf 'After Ringmeow is installed, you can turn UFW on with your SSH port kept open.\n\n'
    printf 'Install UFW now? (recommended) [Y/n] '
    read_answer choice y || return 0
    case "$choice" in
      ''|y|Y|yes|YES)
        if ! run_as_root apt-get -o DPkg::Lock::Timeout=600 install -y -- ufw; then
          printf 'UFW installation failed. Continuing with Ringmeow setup.\n' >&2
          return 0
        fi
        ;;
      *) return 0 ;;
    esac
  fi

  status=$(run_as_root env LC_ALL=C ufw status 2>/dev/null || true)
  case "$status" in
    'Status: active'*) printf 'UFW is active. Ringmeow manages firewall rules for Dashboard access and approved SIP devices.\n' ;;
    'Status: inactive'*) printf 'UFW is installed and off. You can turn it on after Ringmeow is installed.\n' ;;
    *) printf 'UFW is installed. Its status could not be checked.\n' ;;
  esac
}

# The TCP ports the SSH server listens on, one per line; nothing when SSH is
# not in use. Includes the port of the current SSH session.
ssh_ports() {
  {
    if [ -n "${SSH_CONNECTION:-}" ]; then
      printf '%s\n' "$SSH_CONNECTION" | awk '{print $4}'
    fi
    if run_as_root systemctl is-active --quiet ssh.service 2>/dev/null \
      || run_as_root systemctl is-active --quiet sshd.service 2>/dev/null; then
      run_as_root /usr/sbin/sshd -T 2>/dev/null | awk '$1 == "port" {print $2}'
    fi
    if run_as_root systemctl is-active --quiet ssh.socket 2>/dev/null; then
      run_as_root systemctl show -p Listen --value ssh.socket 2>/dev/null \
        | grep -oE ':[0-9]+ \(Stream\)' | tr -dc '0-9\n'
    fi
  } | grep -E '^[0-9]{1,5}$' | awk '$1 >= 1 && $1 <= 65535' | sort -un
}

# Offer to turn on UFW, first allowing SSH from anywhere (like the Dashboard),
# with UFW's "limit" slowing down repeated attempts. Users can restrict SSH
# further themselves. Ringmeow's own Dashboard and SIP rules are managed by
# the service.
turn_on_firewall() {
  [ -x /usr/sbin/ufw ] || return 0
  case "$(run_as_root env LC_ALL=C ufw status 2>/dev/null || true)" in
    'Status: inactive'*) ;;
    *) return 0 ;;
  esac
  ports=$(ssh_ports | tr '\n' ' ' | sed 's/ $//')
  printf '\nThe firewall (UFW) is off.\n'
  printf 'When on, it blocks incoming connections you have not allowed. Ringmeow allows its Dashboard and the phones you approve.\n'
  if [ -n "$ports" ]; then
    printf 'SSH stays open on port %s, like the Dashboard; repeated attempts are slowed down. You can restrict SSH further yourself.\n' "$ports"
  else
    printf 'SSH is not in use on this computer, so no SSH rule is needed.\n'
  fi
  printf 'Turn on the firewall now? (recommended) [Y/n] '
  read_answer choice y || return 0
  case "$choice" in
    ''|y|Y|yes|YES) ;;
    *)
      printf 'The firewall stays off. You can turn it on later from main menu option 8 (Check firewall).\n'
      return 0
      ;;
  esac
  # Rules this run added, so a failure can take them away again and leave
  # UFW as it was. A port that already has a rule of the user's own (for
  # IPv4 or IPv6 only, or with another comment) is left exactly as it is:
  # adding would only rewrite its comment, and removing would delete it.
  added_ssh='' kept_ssh=''
  if ! before=$(run_as_root env LC_ALL=C ufw show added 2>/dev/null); then
    printf 'Could not read the current firewall rules. The firewall stays off.\n' >&2
    return 0
  fi
  for port in $ports; do
    if printf '%s\n' "$before" | grep -Eq "(^| )$port/tcp( |\$)|port $port( |\$)"; then
      kept_ssh="$kept_ssh $port"
      continue
    fi
    if ! run_as_root env LC_ALL=C ufw limit "$port/tcp" comment 'Ringmeow (SSH)' >/dev/null 2>&1; then
      printf 'Could not add the SSH rule for port %s. The firewall stays off.\n' "$port" >&2
      remove_ssh_rules "$added_ssh"
      return 0
    fi
    added_ssh="$added_ssh $port"
  done
  [ -z "$kept_ssh" ] || printf 'Port%s already has a firewall rule of your own, so setup leaves it as it is.\n' "$kept_ssh"
  if run_as_root env LC_ALL=C ufw --force enable >/dev/null 2>&1 \
    && run_as_root env LC_ALL=C ufw status 2>/dev/null | grep -q '^Status: active'; then
    printf 'The firewall is on.'
    [ -z "$ports" ] || printf ' SSH is allowed on port %s.' "$ports"
    printf '\nTo see the rules: sudo ufw status. To turn it off: sudo ufw disable.\n'
  else
    printf 'The firewall could not be turned on here (some containers do not allow it).\n' >&2
    remove_ssh_rules "$added_ssh"
  fi
}

# Takes away the SSH rules turn_on_firewall added, and says what was left.
remove_ssh_rules() {
  left=
  for port in $1; do
    run_as_root env LC_ALL=C ufw delete limit "$port/tcp" >/dev/null 2>&1 || left="$left $port"
  done
  if [ -n "$left" ]; then
    printf 'The SSH rule for port%s could not be taken away again; see sudo ufw status.\n' "$left" >&2
  else
    printf 'Nothing else was changed.\n' >&2
  fi
}

maintenance_supported() {
  # Only offer on recognised APT distributions; exclude unsupported hosts.
  [ -r /etc/os-release ] || return 1
  os_id=$( ( . /etc/os-release; printf '%s' "${ID:-}" ) )
  case "$os_id" in debian|raspbian|ubuntu|linuxmint|zorin) ;; *) return 1 ;; esac
  if [ -e /etc/pve ] || [ -e /usr/bin/pveversion ] ||
     [ -e /etc/umbrel ] || [ -d /home/umbrel/umbrel ] ||
     [ -e /usr/local/bin/umbrel ] || [ -e /etc/umbrel-os ]; then
    return 1
  fi
  [ -d /run/systemd/system ]
}

reboot_supported() {
  maintenance_supported || return 1
  command -v systemd-detect-virt >/dev/null 2>&1 || return 1
  container_type=$(systemd-detect-virt --container 2>/dev/null || :)
  case "$container_type" in none|lxc) return 0 ;; *) return 1 ;; esac
}

os_update_timer_dir=/etc/systemd/system/apt-daily-upgrade.timer.d
os_update_timer_file=$os_update_timer_dir/ringmeow-os-update-time.conf

set_os_update_time() {
  # Install OS updates at 02:00, before Ringmeow's own update (03:00) and reboots (04:00).
  run_as_root sh -c '
    set -eu
    dir=$1 file=$2
    mkdir -p "$dir"
    tmp=$(mktemp "$dir/.ringmeow.XXXXXX")
    trap "rm -f -- \"$tmp\"" EXIT
    printf "# Managed by Ringmeow Setup: OS updates at 02:00, before Ringmeow (03:00) and reboots (04:00).\n[Timer]\nOnCalendar=\nOnCalendar=*-*-* 02:00\nRandomizedDelaySec=15m\n" > "$tmp"
    chmod 0644 "$tmp"
    mv -T -- "$tmp" "$file"
    systemctl daemon-reload
    systemctl restart apt-daily-upgrade.timer
  ' sh "$os_update_timer_dir" "$os_update_timer_file"
}

describe_update_times() {
  printf '\nUpdate times on this computer\n'
  if [ -f "$os_update_timer_file" ]; then
    printf '  Linux security updates: daily at about 02:00\n'
  elif ls "$os_update_timer_dir"/*.conf >/dev/null 2>&1; then
    printf '  Linux security updates: custom schedule (see systemctl list-timers apt-daily-upgrade.timer)\n'
  else
    printf '  Linux security updates: daily at about 06:00 to 07:00 (Debian default)\n'
  fi
  ringmeow_time=$(run_as_root cat /var/lib/ringmeow-update-settings/schedule.json 2>/dev/null | LC_ALL=C sed -n 's/^"\([0-2][0-9]:[0-5][0-9]\)"$/\1/p' || :)
  if [ -n "$ringmeow_time" ]; then
    printf '  Ringmeow updates itself: daily at %s (change under Software updates in the Dashboard)\n' "$ringmeow_time"
  else
    printf '  Ringmeow updates itself: off or not installed (set under Software updates in the Dashboard)\n'
  fi
  reboot_now=$(apt-config shell VALUE Unattended-Upgrade::Automatic-Reboot 2>/dev/null | cut -d "'" -f 2)
  case "$reboot_now" in
    true|yes|1) printf '  Automatic reboots, only when an update needs one: %s\n' "$(apt-config shell VALUE Unattended-Upgrade::Automatic-Reboot-Time 2>/dev/null | cut -d "'" -f 2)" ;;
    *) printf '  Automatic reboots: off\n' ;;
  esac
}

offer_os_update_time() {
  [ -f "$os_update_timer_file" ] && return 0
  ls "$os_update_timer_dir"/*.conf >/dev/null 2>&1 && return 0
  dpkg-query -W -f='${db:Status-Status}' unattended-upgrades 2>/dev/null | grep -qx installed || return 0
  [ -d /run/systemd/system ] || return 0
  printf '\nMove Linux security updates to 02:00, so they finish before Ringmeow updates (03:00) and any reboot (04:00)? [y/N] '
  IFS= read -r time_choice || return 0
  case "$time_choice" in y|Y|yes|YES) ;; *) return 0 ;; esac
  if set_os_update_time; then
    printf 'Linux security updates now run daily at about 02:00.\n'
  else
    printf 'Could not change the update time; the previous schedule is unchanged.\n' >&2
  fi
}

configure_os_updates() {
  apt-config dump | grep -E 'APT::Periodic::|Unattended-Upgrade::Automatic-Reboot' || :
  if ! maintenance_supported; then
    printf 'OS maintenance is not supported on this host.\n'
    return 0
  fi
  offer_os_maintenance
  offer_os_update_time
  describe_update_times
  if ! reboot_supported; then
    printf 'Automatic reboot configuration is unavailable on this system.\n'
    return 0
  fi
  if ! dpkg-query -W -f='${db:Status-Status}' unattended-upgrades 2>/dev/null | grep -qx installed; then
    printf 'Install unattended-upgrades before configuring reboots.\n'
    return 0
  fi
  current_reboot=$(apt-config shell VALUE Unattended-Upgrade::Automatic-Reboot | cut -d "'" -f 2)
  current_time=$(apt-config shell VALUE Unattended-Upgrade::Automatic-Reboot-Time | cut -d "'" -f 2)
  case "$current_reboot" in
    true|yes|1) printf '\nAutomatic reboots: Enabled\nReboot time: %s\n' "${current_time:-now}"; reboot_value=false; action=Disable ;;
    *) printf '\nAutomatic reboots: Disabled\n'; reboot_value=true; action=Enable ;;
  esac
  printf 'Automatic reboots may interrupt active calls.\n'
  printf '1) %s automatic reboots\n0) Return to main menu\nChoose: ' "$action"
  IFS= read -r reboot_choice || return 0
  [ "$reboot_choice" = 1 ] || return 0
  printf 'Apply this reboot policy? [y/N] '
  IFS= read -r confirm || return 0
  case "$confirm" in y|Y|yes|YES) ;; *) return 0 ;; esac
  if ! run_as_root sh -c '
    set -eu
    dest=/etc/apt/apt.conf.d/99ringmeow-reboot
    if [ -e "$dest" ] || [ -L "$dest" ]; then
      [ -f "$dest" ] && [ ! -L "$dest" ] && grep -qx "// Managed by Ringmeow Setup" "$dest" || exit 1
    fi
    tmp=$(mktemp /etc/apt/apt.conf.d/.ringmeow-reboot.XXXXXX)
    trap "rm -f -- \"$tmp\"" EXIT
    printf "// Managed by Ringmeow Setup\nUnattended-Upgrade::Automatic-Reboot \"%s\";\nUnattended-Upgrade::Automatic-Reboot-Time \"04:00\";\nUnattended-Upgrade::Automatic-Reboot-WithUsers \"true\";\n" "$1" > "$tmp"
    chmod 0644 "$tmp"
    mv -T -- "$tmp" "$dest"
  ' sh "$reboot_value"; then
    printf 'Could not save reboot policy.\n' >&2
    return 0
  fi
  printf 'Reboot policy saved. Effective settings:\n'
  apt-config dump | grep -E 'Unattended-Upgrade::Automatic-Reboot' || :
  printf 'Reboots depend on update reboot markers and system/container support.\n'
}

offer_os_maintenance() {
  maintenance_supported || return 0
  # Do not alter existing maintenance policies, even if disabled.
  if dpkg-query -W -f='${db:Status-Status}' unattended-upgrades 2>/dev/null | grep -qx installed ||
     [ -e /etc/apt/apt.conf.d/20auto-upgrades ] ||
     [ -e /etc/apt/apt.conf.d/52ringmeow-os-maintenance ] ||
     grep -Eq 'APT::Periodic::|Unattended-Upgrade::' /etc/apt/apt.conf.d/* 2>/dev/null; then
    printf '%s\n' 'Existing APT maintenance configuration detected; leaving it unchanged.'
    return 0
  fi
  [ -d /run/systemd/system ] || return 0
  printf '\nEnable automatic OS security updates and APT cleanup? [y/N] '
  read_answer choice y || return 0
  case "$choice" in y|Y|yes|YES) ;; *) return 0 ;; esac
  if ! run_as_root apt-get -o DPkg::Lock::Timeout=600 install -y -- unattended-upgrades; then
    printf '%s\n' 'OS maintenance setup failed; Ringmeow remains installed.' >&2
    return 0
  fi
  automatic_reboot=false
  kernel_cleanup=false
  if command -v systemd-detect-virt >/dev/null 2>&1 &&
     ! systemd-detect-virt --container --quiet; then
    kernel_cleanup=true
  fi
  if reboot_supported; then
    printf '\nAllow automatic reboots at 04:00 local time when required by updates? Active calls may be interrupted. [y/N] '
    read_answer reboot_choice n || reboot_choice=no
    case "$reboot_choice" in y|Y|yes|YES) automatic_reboot=true ;; esac
  fi
  if ! run_as_root sh -c 'umask 022; set -C; cat > "$1"' sh /etc/apt/apt.conf.d/52ringmeow-os-maintenance <<MAINTENANCE
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";
APT::Periodic::AutocleanInterval "7";
Unattended-Upgrade::Remove-Unused-Kernel-Packages "$kernel_cleanup";
Unattended-Upgrade::Remove-New-Unused-Dependencies "true";
Unattended-Upgrade::Remove-Unused-Dependencies "true";
Unattended-Upgrade::Automatic-Reboot "$automatic_reboot";
Unattended-Upgrade::Automatic-Reboot-Time "04:00";
Unattended-Upgrade::Automatic-Reboot-WithUsers "true";
MAINTENANCE
  then
    printf '%s\n' 'Could not create maintenance policy; review APT configuration.' >&2
    return 0
  fi
  if ! run_as_root systemctl enable --now apt-daily.timer apt-daily-upgrade.timer; then
    printf '%s\n' 'Could not enable APT timers; review systemd configuration.' >&2
    return 0
  fi
  if ! set_os_update_time; then
    printf '%s\n' 'Could not set the OS update time; Debian'"'"'s default (about 06:00) is used.' >&2
  fi
  printf '%s\n' 'OS maintenance enabled using distribution update origins. Review with sudo unattended-upgrade --dry-run --debug.'
  printf '%s\n' 'Security updates install each night at about 02:00. Ringmeow updates itself at 03:00 (change it in the Dashboard), and reboots, if allowed, happen at 04:00.'
  printf '%s\n' 'OS maintenance is independent of Ringmeow and may restart updated services.'
}

offer_fail2ban() {
  jail_name=ringmeow-dashboard
  filter=/etc/fail2ban/filter.d/$jail_name.conf
  jail=/etc/fail2ban/jail.d/$jail_name.local
  if ! run_as_root test -f "$filter"; then
    printf 'This Ringmeow package does not support the Dashboard Fail2Ban jail.\n'
    return 0
  fi
  if run_as_root test -e "$jail" || run_as_root test -L "$jail"; then
    if run_as_root fail2ban-client status "$jail_name" >/dev/null 2>&1; then
      printf 'Ringmeow Dashboard Fail2Ban protection is active.\n'
    else
      printf 'A Ringmeow Fail2Ban jail is already configured. Check it with: sudo fail2ban-client status %s\n' "$jail_name"
    fi
    return 0
  fi

  printf '\nFail2Ban blocks new TCP connections from an IP for 15 minutes after five failed Dashboard logins.\n'
  printf 'Enable this protection for direct Dashboard connections? [y/N] '
  read_answer choice y || return 0
  case "$choice" in y|Y|yes|YES) ;; *) return 0 ;; esac

  if ! run_as_root apt-get -o DPkg::Lock::Timeout=600 install -y -- fail2ban python3-systemd nftables; then
    printf 'Fail2Ban dependencies could not be installed. Ringmeow is still installed.\n' >&2
    return 0
  fi
  if ! run_as_root sh -c 'umask 022; set -C; cat > "$1"' sh "$jail" <<JAIL
# Managed by Ringmeow Setup
[$jail_name]
enabled = true
backend = systemd
usedns = no
maxretry = 5
findtime = 10m
bantime = 15m
action = nftables[type=allports, protocol=tcp]
JAIL
  then
    printf 'Could not write the Ringmeow Fail2Ban jail.\n' >&2
    return 0
  fi
  if run_as_root fail2ban-client -t &&
    run_as_root systemctl start fail2ban.service &&
    run_as_root fail2ban-client reload &&
    run_as_root fail2ban-client status "$jail_name" >/dev/null 2>&1; then
    printf 'Fail2Ban is active for Ringmeow Dashboard logins.\n'
  else
    run_as_root fail2ban-client stop "$jail_name" >/dev/null 2>&1 || true
    run_as_root rm -f -- "$jail"
    printf 'Could not activate the Ringmeow Fail2Ban jail. Its configuration was removed.\n' >&2
  fi
}

health_diagnostics() {
  printf '\nRingmeow health diagnostics\n'
  name=ringmeow
  dpkg-query -W -f='${Package} ${Version} ${db:Status-Status}\n' "$name" 2>/dev/null || printf 'Package not installed.\n'
  printf 'Setup assistant: this copy is version %s' "$setup_version"
  if last=$(cat "$setup_record" 2>/dev/null) && [ -n "$last" ]; then
    printf '; last install or repair used %s (at %s)\n' "${last%% *}" "${last#* }"
  else
    printf '\n'
  fi
  for unit in "$name.service" apt-daily.timer apt-daily-upgrade.timer; do
    printf '%s: ' "$unit"
    systemctl is-active "$unit" || :
  done
  nightly_report
  printf '\nPackage integrity (no output means no detected differences):\n'
  run_as_root dpkg -V "$name" || :
  printf '\nDisk space:\n'
  df -h / /var/lib 2>/dev/null || :
  printf 'Modified configuration files are not necessarily errors.\n'
}

# --- network section (menu option 7) ---
# See the IP address, make it static, change it, or go back to automatic
# (DHCP). Changes are made only through NetworkManager (nmcli), and every
# change first sets up an automatic undo: unless it is kept within about two
# minutes, the old settings come back by themselves, so a lost SSH connection
# always returns.
net_undo_unit=ringmeow-network-undo
net_change_unit=ringmeow-network-change
net_undo_seconds=150
# One menu session at a time may use this section (flock on this file).
net_lock=/run/lock/ringmeow-network.lock
# Run by systemd (inner sh): sets the ipv4 settings and brings the connection
# up. Its exit status is nmcli's, so a failed change or undo shows as failed;
# Ringmeow is restarted either way, to bind to the IP address it now has.
# shellcheck disable=SC2016 # Expanded by the inner sh, from its arguments.
net_set_ipv4='if nmcli connection modify "$1" ipv4.method "$2" ipv4.addresses "$3" ipv4.gateway "$4" ipv4.dns "$5" && nmcli connection up "$1"; then r=0; else r=1; fi; systemctl try-restart ringmeow.service || :; exit "$r"'

# Whether this computer's network can be changed here: NetworkManager running,
# and not a container or WSL (their network is set by the host).
net_manageable() {
  command -v nmcli >/dev/null 2>&1 || return 1
  systemctl is-active --quiet NetworkManager 2>/dev/null || return 1
  case "$(systemd-detect-virt --container 2>/dev/null || :)" in ''|none) ;; *) return 1 ;; esac
  ! grep -qiE 'microsoft|wsl' /proc/sys/kernel/osrelease 2>/dev/null
}

net_details() {
  route=$(ip -4 route show default 2>/dev/null | head -n 1)
  net_dev=$(printf '%s\n' "$route" | awk '{ for (i = 1; i < NF; i++) if ($i == "dev") { print $(i + 1); exit } }')
  net_gateway=$(printf '%s\n' "$route" | awk '$2 == "via" { print $3; exit }')
  net_cidr=
  [ -z "$net_dev" ] || net_cidr=$(ip -4 -o address show dev "$net_dev" scope global 2>/dev/null | awk '{ print $4; exit }')
  net_ip=${net_cidr%/*}
  net_uuid='' net_method='' net_dns=''
  [ -n "$net_dev" ] && net_manageable || return 0
  net_uuid=$(nmcli -g GENERAL.CON-UUID device show "$net_dev" 2>/dev/null) || net_uuid=
  [ -n "$net_uuid" ] || return 0
  net_method=$(nmcli -g ipv4.method connection show "$net_uuid" 2>/dev/null) || net_method=
  net_dns=$(nmcli -g IP4.DNS device show "$net_dev" 2>/dev/null | tr '|\n' '  ' | tr -s ' ' | sed 's/^ //; s/ $//')
}

# The Dashboard address at IP address $1, from Ringmeow's runtime file.
net_dashboard_url() {
  python3 -I - "$1" <<'PY' 2>/dev/null
import ipaddress, json, sys
try:
    status = json.load(open("/run/ringmeow/connection.json"))
    port = status.get("webPort")
    ip = ipaddress.IPv4Address(sys.argv[1])
except (OSError, ValueError, AttributeError):
    sys.exit(1)
if type(port) is not int or not 0 < port < 65536:
    sys.exit(1)
scheme = "http" if status.get("adminMode") == "http" else "https"
print(f"{scheme}://{ip}" + ("" if (scheme, port) in (("https", 443), ("http", 80)) else f":{port}"))
PY
}

# Checks a new IP address $1 for the network $2 (the current IP/prefix) with
# router $3. Prints why it can't be used, if it can't.
net_check_ip() {
  python3 -I - "$1" "$2" "$3" <<'PY'
import ipaddress, sys
new, current, router = sys.argv[1:4]
try:
    ip = ipaddress.IPv4Address(new.strip())
except ValueError:
    sys.exit("That is not an IPv4 address. It looks like 192.168.1.50.")
here = ipaddress.IPv4Interface(current)
net = here.network
if not ip.is_private:
    sys.exit("Use a private IP address from your home network, like the one it has now.")
if ip not in net:
    sys.exit(f"Use an IP address in your home network ({net}), so your phones and router can still reach it.")
if ip in (net.network_address, net.broadcast_address):
    sys.exit("That IP address is reserved for the network itself. Choose another one.")
if router and ip == ipaddress.IPv4Address(router):
    sys.exit("That is your router's IP address. Choose another one.")
if ip == here.ip:
    sys.exit("That is the IP address it has now.")
PY
}

# Whether another device already answers at IP address $1.
net_in_use() {
  command -v ping >/dev/null 2>&1 && ping -c 2 -W 1 -- "$1" >/dev/null 2>&1
}

# Applies ipv4.method $1, ipv4.addresses $2, ipv4.gateway $3 and ipv4.dns $4
# to the connection $net_uuid, with the automatic undo set up first.
net_apply() {
  # Never replace an undo that is still waiting, running or not known.
  case "$(net_undo_status)" in
    none|restored) ;;
    *) printf 'A network change from before is not finished, so nothing was changed.\n' >&2; return 1 ;;
  esac
  old_addresses=$(nmcli -g ipv4.addresses connection show "$net_uuid" 2>/dev/null) || return 1
  old_gateway=$(nmcli -g ipv4.gateway connection show "$net_uuid" 2>/dev/null) || return 1
  old_dns=$(nmcli -g ipv4.dns connection show "$net_uuid" 2>/dev/null) || return 1
  for unit in "$net_undo_unit.timer" "$net_undo_unit.service" "$net_change_unit.timer" "$net_change_unit.service"; do
    run_as_root systemctl stop "$unit" >/dev/null 2>&1 || :
    run_as_root systemctl reset-failed "$unit" >/dev/null 2>&1 || :
  done
  # Both run as oneshot services that stay "active" once they succeed and
  # "failed" if nmcli failed, so their result can be checked afterwards.
  if ! run_as_root systemd-run --quiet --unit="$net_undo_unit" --on-active="$net_undo_seconds" --timer-property=AccuracySec=1s \
    --property=Type=oneshot --property=RemainAfterExit=yes \
    /bin/sh -c "$net_set_ipv4" sh "$net_uuid" "$net_method" "$old_addresses" "$old_gateway" "$old_dns"; then
    printf 'Could not set up the automatic undo, so nothing was changed.\n' >&2
    return 1
  fi
  # A few seconds later and outside this session, so a dropped SSH
  # connection can't stop it halfway.
  if ! run_as_root systemd-run --quiet --unit="$net_change_unit" --on-active=5 --timer-property=AccuracySec=1s \
    --property=Type=oneshot --property=RemainAfterExit=yes \
    /bin/sh -c "$net_set_ipv4" sh "$net_uuid" "$1" "$2" "$3" "$4"; then
    run_as_root systemctl stop "$net_undo_unit.timer" >/dev/null 2>&1 || :
    printf 'Could not change the network settings. Nothing was changed.\n' >&2
    return 1
  fi
}

# The systemd property $2 of unit $1. Fails when it can't be read, so an
# unknown state is never mistaken for a known one.
net_unit() {
  value=$(systemctl show -p "$2" --value "$1" 2>/dev/null) && [ -n "$value" ] && printf '%s\n' "$value"
}

# Where the automatic undo is: pending (its timer has not gone off and it has
# not started), restored (it worked: the old settings are back), restoring
# (running now), failed (it ran but could not put them back), none (nothing
# waiting), or unknown (can't be read). A timer that has gone off can still
# read "active" (SubState running or elapsed), so the timer's SubState and
# the service's own state are what tell.
net_undo_status() {
  if ! timer=$(net_unit "$net_undo_unit.timer" SubState) || ! service=$(net_unit "$net_undo_unit.service" ActiveState); then
    echo unknown
    return
  fi
  case "$service" in
    active) echo restored ;;
    failed) echo failed ;;
    inactive) if [ "$timer" = waiting ]; then echo pending; else echo none; fi ;;
    *) echo restoring ;;
  esac
}

net_failed_undo_advice() {
  printf 'The automatic undo could not put the old network settings back, so the network may be\n' >&2
  printf 'part changed. If it does not work, restart the computer from its own screen and keyboard.\n' >&2
}

net_undo_pending() {
  [ "$(net_undo_status)" = pending ]
}

net_change_state() {
  net_unit "$net_change_unit.service" ActiveState
}

# Whether the change is still waiting to start: its timer has not gone off.
net_change_waiting() {
  [ "$(net_unit "$net_change_unit.timer" SubState)" = waiting ]
}

# How the change went: worked, failed, or waiting (not finished, or not
# readable, within about a minute). The service's own state decides; waits
# while it is still to start or still running.
net_change_result() {
  tries=0
  while :; do
    state=$(net_change_state) || state=unknown
    case "$state" in
      active) echo worked; return 0 ;;
      failed) echo failed; return 0 ;;
      activating|reloading|unknown) ;;
      *) net_change_waiting || { echo failed; return 0; } ;;
    esac
    [ "$tries" -lt 60 ] || { echo waiting; return 0; }
    tries=$((tries + 1))
    sleep 1
  done
}

# Switches back now. It goes on only once it is certain the change can no
# longer start and is not running, so the change can never take effect after
# the undo; whenever that is uncertain, or the undo fails, the automatic undo
# is left armed to put the old settings back by itself.
net_switch_back() {
  run_as_root systemctl stop "$net_change_unit.timer" >/dev/null 2>&1 || :
  if ! timer=$(net_unit "$net_change_unit.timer" SubState) || [ "$timer" = waiting ]; then
    printf 'Could not cancel the change that is about to be made. The automatic undo stays on\n' >&2
    printf 'and puts the old network settings back by itself in about 2 minutes.\n' >&2
    return 1
  fi
  tries=0
  while :; do
    state=$(net_change_state) || state=unknown
    case "$state" in activating|reloading|unknown) ;; *) break ;; esac
    [ "$tries" -lt 60 ] || break
    tries=$((tries + 1))
    sleep 1
  done
  case "$state" in
    activating|reloading)
      printf 'The change is still being made. The old network settings come back by themselves in about 2 minutes.\n' >&2
      return 1
      ;;
    unknown)
      printf 'Could not check the change. The automatic undo stays on and puts the old network settings back\n' >&2
      printf 'by itself in about 2 minutes.\n' >&2
      return 1
      ;;
  esac
  if ! run_as_root systemctl start "$net_undo_unit.service"; then
    printf 'Could not switch back just now. The automatic undo tries again by itself in about 2 minutes.\n' >&2
    printf 'If the network still does not work after that, restart the computer from its own screen and keyboard.\n' >&2
    return 1
  fi
  run_as_root systemctl stop "$net_undo_unit.timer" >/dev/null 2>&1 || :
  printf 'Switched back to the old network settings.\n'
}

# Keeps the new settings ($1 = yes), only once the change has worked and
# while the automatic undo has still not started, or switches back now.
net_keep() {
  case "$(net_undo_status)" in
    pending) ;;
    restored)
      printf 'Too late: the old network settings have already come back.\n'
      return 1
      ;;
    restoring)
      printf 'The automatic undo is putting the old network settings back right now.\n'
      return 1
      ;;
    failed)
      net_failed_undo_advice
      return 1
      ;;
    unknown)
      printf 'Could not check the automatic undo, so nothing was changed now.\n' >&2
      printf 'If a change is waiting, it switches back by itself in about 2 minutes.\n' >&2
      return 1
      ;;
    *)
      printf 'There is no network change waiting to be kept or switched back.\n'
      return 1
      ;;
  esac
  if [ "$1" != yes ]; then
    net_switch_back
    return
  fi
  if [ "$(net_change_result)" != worked ]; then
    printf 'The new network settings did not take effect, so they cannot be kept.\n' >&2
    net_switch_back
    return 1
  fi
  run_as_root systemctl stop "$net_undo_unit.timer" >/dev/null 2>&1 || :
  # The undo may have gone off while waiting for the change or just before
  # its timer was stopped.
  case "$(net_undo_status)" in
    none) printf 'Kept. The new network settings stay.\n' ;;
    restored)
      printf 'Too late: the automatic undo has just put the old network settings back.\n'
      return 1
      ;;
    restoring)
      printf 'Too late: the automatic undo is putting the old network settings back right now.\n'
      return 1
      ;;
    failed)
      net_failed_undo_advice
      return 1
      ;;
    *)
      printf 'Could not keep the new settings; they switch back by themselves shortly.\n' >&2
      return 1
      ;;
  esac
}

net_is_yes() {
  case "$(printf '%s' "$1" | tr '[:upper:]' '[:lower:]')" in y|yes) return 0 ;; esac
  return 1
}

# After a change: asks to keep it. A lost connection never answers, and the
# undo then switches back by itself.
net_confirm() {
  sleep 8
  printf '\nCan you still use this computer as normal? Type yes to keep the new settings.\n'
  printf 'Anything else switches back now; with no answer they switch back by themselves in about 2 minutes: '
  IFS= read -r keep || keep=
  if net_is_yes "$keep"; then net_keep yes; else net_keep no; fi
}

net_after_new_ip() {
  printf '\nAfter the change:\n'
  printf '  1. Open the Dashboard at its new address%s.\n' "$(url=$(net_dashboard_url "$1") && printf ': %s' "$url")"
  printf '  2. In Phones, save your SIP network settings again (Ringmeow pauses SIP until you do).\n'
  printf '  3. On every phone or adaptor, change the Server to %s.\n' "$1"
  printf 'With Only these IP addresses, the phones'"'"' own IP addresses (Additional SIP device IP addresses in Phones)\n'
  printf 'stay as they are; check them only if a phone has also moved.\n'
  printf 'Tip: also reserve %s in your router, so it never gives it to another device.\n' "$1"
}

# Main menu option 7, one session at a time.
network_review() {
  printf '\nNetwork and IP address\n'
  if command -v flock >/dev/null 2>&1 && [ -d "${net_lock%/*}" ] && [ -w "${net_lock%/*}" ]; then
    exec 9>>"$net_lock"
    if ! flock -n 9; then
      exec 9>&-
      printf 'Another session is using this section right now. Try again when it has finished.\n'
      return 0
    fi
    net_menu
    status=$?
    exec 9>&-
    return "$status"
  fi
  net_menu
}

net_menu() {
  case "$(net_undo_status)" in
    pending)
      printf '\nYou changed the network settings. They switch back by themselves in about 2 minutes unless you keep them.\n'
      printf 'Keep the new settings? [y/N] '
      IFS= read -r keep || keep=
      if net_is_yes "$keep"; then net_keep yes; else net_keep no; fi
      ;;
    failed)
      printf '\n'
      net_failed_undo_advice
      printf 'Try again now to put the old network settings back? [Y/n] '
      # Only a clear No gives up the undo; no answer leaves it as it is, and
      # anything else asks again.
      while :; do
        if ! IFS= read -r again; then again=eof; break; fi
        case "$(printf '%s' "$again" | tr '[:upper:]' '[:lower:]')" in
          ''|y|yes) again=yes; break ;;
          n|no) again=no; break ;;
        esac
        printf 'Please type y or n: '
      done
      case "$again" in
        yes) net_switch_back || : ;;
        no)
          printf 'Are you sure? The network settings then stay as they are now, with no automatic undo. [y/N] '
          IFS= read -r sure || sure=
          if net_is_yes "$sure"; then
            run_as_root systemctl stop "$net_undo_unit.timer" "$net_undo_unit.service" >/dev/null 2>&1 || :
            run_as_root systemctl reset-failed "$net_undo_unit.service" >/dev/null 2>&1 || :
            if [ "$(net_undo_status)" = none ]; then
              printf 'The network settings stay as they are now.\n'
            else
              printf 'Could not turn off the automatic undo; nothing else was changed.\n' >&2
            fi
          else
            printf 'Nothing was changed. The automatic undo is left as it is.\n'
          fi
          ;;
        *) printf '\nNothing was changed. The automatic undo is left as it is.\n' ;;
      esac
      ;;
  esac
  # New changes only once nothing from before is waiting, running or unknown.
  case "$(net_undo_status)" in
    none|restored) net_blocked= ;;
    pending) net_blocked='The change from before is still waiting to be kept or switched back.' ;;
    restoring) net_blocked='The automatic undo is putting the old network settings back right now.' ;;
    failed) net_blocked='The automatic undo could not put the old network settings back.' ;;
    *) net_blocked='Could not check the network change from before.' ;;
  esac
  net_details
  if [ -z "$net_ip" ]; then
    printf 'This computer has no IPv4 address on a network right now.\n'
    ip -brief address 2>/dev/null || :
    printf 'No network settings have been changed.\n'
    return 0
  fi
  case "$net_method" in
    auto) kind='automatic (DHCP): your router chooses it, so it can change' ;;
    manual) kind='static: set on this computer' ;;
    *) kind='set outside NetworkManager' ;;
  esac
  printf '\nIP address:  %s (on %s, %s)\n' "$net_ip" "$net_dev" "$kind"
  printf 'Router:      %s\n' "${net_gateway:-not found}"
  [ -z "$net_dns" ] || printf 'DNS servers: %s\n' "$net_dns"
  if url=$(net_dashboard_url "$net_ip"); then printf 'Dashboard:   %s\n' "$url"; fi
  if [ -n "$net_blocked" ]; then
    printf '\n%s\nNo new change can be made until it has finished. Try again in a few minutes.\n' "$net_blocked"
    printf 'No network settings have been changed.\n'
    return 0
  fi
  if [ -z "$net_uuid" ] || [ -z "$net_gateway" ] || { [ "$net_method" != auto ] && [ "$net_method" != manual ]; } || [ ! -t 0 ]; then
    printf '\nRecommended: reserve this IP address in your router (DHCP reservation), so it never changes.\n'
    printf 'This computer'"'"'s IP address can only be changed here on systems that use NetworkManager.\n'
    printf 'For Proxmox LXC, Docker or WSL, set the IP address on the host.\n'
    printf 'No network settings have been changed.\n'
    return 0
  fi
  if [ -n "${SSH_CONNECTION:-}" ] || [ -n "${SSH_TTY:-}" ]; then
    printf '\nYou are connected over SSH. If a change cuts you off, it switches back by itself in about 2 minutes.\n'
  fi
  printf '\n'
  [ "$net_method" = manual ] || printf '  1) Make this IP address static (keep %s)\n' "$net_ip"
  printf '  2) Change to a different IP address\n'
  [ "$net_method" != manual ] || printf '  3) Go back to automatic (DHCP)\n'
  printf '  0) Back\n\nChoose an option: '
  IFS= read -r choice || return 0
  dns=${net_dns:-$net_gateway}
  dns=$(printf '%s' "$dns" | tr ' ' ',')
  case "$choice" in
    1)
      [ "$net_method" != manual ] || { printf 'It is already static.\n'; return 0; }
      printf '\n%s stays the IP address of this computer, set here instead of by the router.\n' "$net_ip"
      printf 'The Dashboard address and your phones'"'"' Server setting stay the same.\n'
      printf 'Tip: also reserve %s in your router, so it never gives it to another device.\n' "$net_ip"
      printf 'Make %s static? [Y/n] ' "$net_ip"
      IFS= read -r confirm || return 0
      case "$confirm" in ''|y|Y|yes|YES|Yes) ;; *) printf 'No network settings have been changed.\n'; return 0 ;; esac
      net_apply manual "$net_cidr" "$net_gateway" "$dns" || return 0
      printf 'Making %s static in a few seconds...\n' "$net_ip"
      net_confirm
      ;;
    2)
      printf '\nChoose an IP address in your home network that no other device uses.\n'
      printf 'Pick one outside the range your router hands out automatically (its DHCP range).\n'
      printf 'New IP address (Enter to cancel): '
      IFS= read -r new_ip || return 0
      new_ip=$(printf '%s' "$new_ip" | tr -d '[:space:]')
      [ -n "$new_ip" ] || { printf 'No network settings have been changed.\n'; return 0; }
      if ! why=$(net_check_ip "$new_ip" "$net_cidr" "$net_gateway" 2>&1); then
        printf '%s\nNo network settings have been changed.\n' "$why"
        return 0
      fi
      if net_in_use "$new_ip"; then
        printf 'Another device already answers at %s. Choose another one.\nNo network settings have been changed.\n' "$new_ip"
        return 0
      fi
      net_after_new_ip "$new_ip"
      if [ -n "${SSH_CONNECTION:-}" ] || [ -n "${SSH_TTY:-}" ]; then
        printf '\nThis SSH connection will stop. Connect again to %s within 2 minutes, run the setup\n' "$new_ip"
        printf 'assistant and choose 7 to keep the new IP address, or it switches back by itself.\n'
      fi
      printf 'Change the IP address from %s to %s? [y/N] ' "$net_ip" "$new_ip"
      IFS= read -r confirm || return 0
      case "$confirm" in y|Y|yes|YES|Yes) ;; *) printf 'No network settings have been changed.\n'; return 0 ;; esac
      net_apply manual "$new_ip/${net_cidr#*/}" "$net_gateway" "$dns" || return 0
      printf 'Changing the IP address to %s in a few seconds...\n' "$new_ip"
      net_confirm
      ;;
    3)
      [ "$net_method" = manual ] || { printf 'It is already automatic.\n'; return 0; }
      printf '\nYour router will choose the IP address again, and it may change.\n'
      printf 'If it changes, open the Dashboard at the new address, save your SIP network settings\n'
      printf 'again in Phones and change the Server on every phone. Reserving an IP address\n'
      printf 'in your router avoids this.\n'
      printf 'Go back to automatic (DHCP)? [y/N] '
      IFS= read -r confirm || return 0
      case "$confirm" in y|Y|yes|YES|Yes) ;; *) printf 'No network settings have been changed.\n'; return 0 ;; esac
      net_apply auto '' '' '' || return 0
      printf 'Going back to automatic in a few seconds...\n'
      net_confirm
      ;;
    *) printf 'No network settings have been changed.\n' ;;
  esac
}
# --- end of network section ---

firewall_review() {
  printf '\nFirewall checks\n'
  if command -v ufw >/dev/null 2>&1; then
    run_as_root env LC_ALL=C ufw status verbose || :
  else
    printf 'UFW is not available.\n'
  fi
  if command -v nft >/dev/null 2>&1; then
    printf 'nftables tables:\n'
    run_as_root nft list tables || :
  fi
  if command -v firewall-cmd >/dev/null 2>&1; then
    run_as_root firewall-cmd --state || :
  fi
  if [ -n "${SSH_CONNECTION:-}" ]; then
    printf 'SSH connection (client IP, client port, server IP, server port): %s\n' "$SSH_CONNECTION"
  fi
  if [ -t 0 ]; then turn_on_firewall; fi
  if run_as_root fail2ban-client status "ringmeow-dashboard" >/dev/null 2>&1; then
    printf 'Ringmeow Dashboard Fail2Ban protection: Enabled (active).\n'
  else
    offer_fail2ban
  fi
}

# Whether a computer name is one the system came with rather than one
# someone chose. Uses $container_type (WSL copies Windows' own names).
factory_hostname() {
  case "$(printf '%s' "$1" | LC_ALL=C tr '[:upper:]' '[:lower:]')" in
    raspberrypi|raspberry|pi|debian|ubuntu|dietpi|armbian|localhost|localhost.localdomain) return 0 ;;
    desktop-???????|laptop-???????) [ "$container_type" = wsl ] ;;
    *) return 1 ;;
  esac
}

# During setup: offer to rename a computer that still has its factory name
# to ringmeow. A name someone chose is left alone, and so are containers,
# whose names are set where they are managed.
offer_default_hostname() {
  current=$(hostname 2>/dev/null || cat /etc/hostname 2>/dev/null || :)
  container_type=$(systemd-detect-virt --container 2>/dev/null || :)
  if [ "$container_type" = wsl ] || grep -qiE 'microsoft|wsl' /proc/sys/kernel/osrelease 2>/dev/null; then
    container_type=wsl
  fi
  case "$container_type" in ''|none|wsl) ;; *) return 0 ;; esac
  factory_hostname "$current" || return 0
  new_name=ringmeow
  printf '\nThis computer still has its factory name, %s.\n' "$current"
  printf 'Ringmeow can rename it to %s, so on your home network it can be found as %s.local.\n' "$new_name" "$new_name"
  printf 'If you have more than one Ringmeow computer, give each its own name from main menu option 9.\n'
  printf 'Rename this computer to %s? (recommended) [Y/n] ' "$new_name"
  read_answer confirm y || return 0
  case "$confirm" in
    ''|y|Y|yes|YES) rename_computer ;;
    *) printf 'The name stays %s. You can change it later from main menu option 9.\n' "$current" ;;
  esac
}

change_hostname() {
  printf '\nChange the computer name (hostname)\n'
  current=$(hostname 2>/dev/null || cat /etc/hostname 2>/dev/null || :)
  printf 'Current name: %s\n' "${current:-unknown}"
  container_type=$(systemd-detect-virt --container 2>/dev/null || :)
  if [ "$container_type" = wsl ] || grep -qiE 'microsoft|wsl' /proc/sys/kernel/osrelease 2>/dev/null; then
    container_type=wsl
    printf 'This is WSL on Windows. WSL normally names Linux after the Windows computer;\n'
    printf 'Ringmeow can save your own name in /etc/wsl.conf, used each time WSL starts.\n'
  fi
  case "$container_type" in
    lxc)
      printf 'This is a Proxmox LXC container: change its hostname in Proxmox (container, DNS, Hostname).\n'
      printf 'No changes have been made.\n'
      return 0
      ;;
    ''|none|wsl) ;;
    *)
      printf 'This system runs in a container. Change its hostname where the container is managed.\n'
      printf 'No changes have been made.\n'
      return 0
      ;;
  esac
  printf 'Use letters, numbers and hyphens, up to 63 characters, for example ringmeow or kitchen-pi.\n'
  printf 'New name (Enter to cancel): '
  IFS= read -r new_name || return 0
  new_name=$(printf '%s' "$new_name" | LC_ALL=C sed 's/^[[:space:]]*//;s/[[:space:]]*$//' | LC_ALL=C tr '[:upper:]' '[:lower:]')
  [ -n "$new_name" ] || { printf 'No changes have been made.\n'; return 0; }
  if [ "${#new_name}" -gt 63 ] || ! printf '%s\n' "$new_name" | LC_ALL=C grep -Eqx '[a-z0-9]([a-z0-9-]*[a-z0-9])?'; then
    printf 'That name cannot be used. Use letters, numbers and hyphens, not starting or ending with a hyphen.\n'
    return 0
  fi
  if printf '%s\n' "$new_name" | LC_ALL=C grep -Eqx '[0-9]+'; then
    printf 'That name cannot be used. Include at least one letter.\n'
    return 0
  fi
  if [ "$new_name" = "$current" ]; then
    printf 'The computer is already called %s. No changes have been made.\n' "$new_name"
    return 0
  fi
  printf 'Rename this computer from %s to %s? [y/N] ' "${current:-unknown}" "$new_name"
  IFS= read -r confirm || return 0
  case "$confirm" in y|Y|yes|YES) ;; *) printf 'No changes have been made.\n'; return 0 ;; esac
  rename_computer
}

# Renames this computer from $current to $new_name; $container_type is empty,
# none or wsl. On WSL the name is saved for the next time WSL starts.
rename_computer() {
  if [ "$container_type" = wsl ]; then
    # Set [network] hostname in /etc/wsl.conf, keeping every other setting.
    if run_as_root sh -c '
      set -eu
      new=$1 conf=/etc/wsl.conf
      [ ! -L "$conf" ] || exit 1
      [ ! -e "$conf" ] || cp -p "$conf" "$conf.ringmeow-before-rename"
      temporary=$(mktemp /etc/.wsl.conf.XXXXXX)
      trap "rm -f -- \"$temporary\"" EXIT
      { [ ! -e "$conf" ] || cat "$conf"; } | awk -v new="$new" '"'"'
        function put() { if (!done) print "hostname = " new; done = 1 }
        /^[[:space:]]*\[/ {
          if (section) put()
          section = ($0 ~ /^[[:space:]]*\[network\][[:space:]]*$/)
          print; next
        }
        section && /^[[:space:]]*hostname[[:space:]]*=/ { put(); next }
        { print }
        END {
          if (section) put()
          if (!done) { if (NR > 0) print ""; print "[network]"; print "hostname = " new }
        }
      '"'"' > "$temporary"
      chmod 0644 "$temporary"
      mv -f -- "$temporary" "$conf"
    ' sh "$new_name"; then
      printf 'Saved: this Linux will be called %s from the next time WSL starts.\n' "$new_name"
      printf 'To use it now, open PowerShell in Windows and run: wsl --shutdown\n'
      printf 'then open your Linux terminal again. Ringmeow starts again with WSL if systemd is enabled.\n'
      if [ -e /etc/wsl.conf.ringmeow-before-rename ]; then
        printf 'The previous settings were saved as /etc/wsl.conf.ringmeow-before-rename.\n'
      fi
    else
      printf 'The name could not be saved in /etc/wsl.conf.\n' >&2
    fi
    return 0
  fi
  # One root step: keep /etc/hosts resolving the new name so sudo keeps working.
  if run_as_root sh -c '
    set -eu
    new=$1
    if [ -f /etc/hosts ]; then
      cp -p /etc/hosts /etc/hosts.ringmeow-before-rename
      temporary=$(mktemp /etc/.hosts.XXXXXX)
      awk -v new="$new" '"'"'
        $1 == "127.0.1.1" { if (!done) print "127.0.1.1\t" new; done = 1; next }
        { print }
        END { if (!done) print "127.0.1.1\t" new }
      '"'"' /etc/hosts > "$temporary"
      chmod 0644 "$temporary"
      if ! mv -f "$temporary" /etc/hosts 2>/dev/null; then
        cat "$temporary" > /etc/hosts
        rm -f "$temporary"
      fi
    fi
    if command -v hostnamectl >/dev/null 2>&1 && hostnamectl set-hostname "$new" 2>/dev/null; then
      :
    else
      printf "%s\n" "$new" > /etc/hostname
      hostname "$new"
    fi
  ' sh "$new_name"; then
    printf 'This computer is now called %s.\n' "$new_name"
    printf 'Ringmeow keeps working and its Dashboard address by IP address has not changed.\n'
    printf 'On your home network it may now be reachable as %s.local (and no longer as %s.local).\n' "$new_name" "${current:-the old name}"
    printf 'Open terminals show the new name after you log in again. The previous /etc/hosts was saved as /etc/hosts.ringmeow-before-rename.\n'
  else
    printf 'The computer name could not be changed.\n' >&2
  fi
}

# Start-up logo: a Plymouth boot screen with the Ringmeow logo. Setup adds it
# by itself on a Raspberry Pi or a Debian PC that starts with GRUB (never in
# containers, WSL or on a Proxmox host). Main menu option 12 turns it off and
# setup then leaves it off; uninstall takes it away. Turning it off puts back
# everything it changed.
boot_logo_state=/var/lib/ringmeow-boot-logo

boot_logo_helper_text() {
  cat <<'RINGMEOW_BOOT_LOGO_HELPER'
#!/bin/sh
# Ringmeow start-up logo: run as root by the Ringmeow setup script.
#   on pi CMDLINE | on grub   add the logo
#   refresh [pi CMDLINE|grub] put back what an upgrade took away, update the logo files
#   off remember | off forget take it away and put back what was there before
set -u
umask 022
PATH=/usr/sbin:/usr/bin:/sbin:/bin
export PATH DEBIAN_FRONTEND=noninteractive
state=/var/lib/ringmeow-boot-logo
theme=/usr/share/plymouth/themes/ringmeow
grub_cfg=/etc/default/grub.d/ringmeow-boot-logo.cfg
conf=/etc/plymouth/plymouthd.conf
words='quiet splash plymouth.ignore-serial-consoles'

say() { printf '%s\n' "$*"; }

# Rebuild the start-up files (initramfs) where this computer uses them.
rebuild() {
  command -v update-initramfs >/dev/null 2>&1 || return 0
  case "$(cat "$state/method" 2>/dev/null)" in
    pi) grep -qsE '^[[:space:]]*(auto_initramfs=1|initramfs[[:space:]])' /boot/firmware/config.txt /boot/config.txt || return 0 ;;
  esac
  if ! update-initramfs -u -k all > "$state/initramfs.log" 2>&1; then
    tail -n 5 "$state/initramfs.log" >&2
    return 1
  fi
}

# Write a Raspberry Pi kernel command line safely: one line that still
# names the root file system, written next to the old one and then moved.
write_cmdline() {
  case "$2" in *root=*) ;; *) return 1 ;; esac
  printf '%s\n' "$2" > "$1.ringmeow-new" && sync && mv -f "$1.ringmeow-new" "$1" && sync
}

theme_files() {
  theme=${1:-$theme}
  mkdir -p "$theme"
  cat > "$theme/ringmeow.plymouth" <<'RINGMEOW_PLYMOUTH'
[Plymouth Theme]
Name=Ringmeow
Description=Ringmeow start-up logo
ModuleName=script

[script]
ImageDir=/usr/share/plymouth/themes/ringmeow
ScriptFile=/usr/share/plymouth/themes/ringmeow/ringmeow.script
RINGMEOW_PLYMOUTH
  cat > "$theme/ringmeow.script" <<'RINGMEOW_SCRIPT'
# Ringmeow start-up logo: the logo in the middle of a navy screen, and a
# password box if the disk needs unlocking. Written by the Ringmeow setup
# script; "Start-up logo" in its menu turns it off.
Window.SetBackgroundTopColor(0.043, 0.184, 0.329);
Window.SetBackgroundBottomColor(0.043, 0.184, 0.329);

screen_width = Window.GetWidth();
screen_height = Window.GetHeight();

logo.image = Image("logo.png");
if (logo.image.GetWidth() > screen_width * 0.8) {
  scale = screen_width * 0.8 / logo.image.GetWidth();
  logo.image = logo.image.Scale(Math.Int(logo.image.GetWidth() * scale), Math.Int(logo.image.GetHeight() * scale));
}
logo.sprite = Sprite(logo.image);
logo.x = Window.GetX() + screen_width / 2 - logo.image.GetWidth() / 2;
logo.y = Window.GetY() + screen_height / 2 - logo.image.GetHeight() / 2;
logo.sprite.SetPosition(logo.x, logo.y, 1);

prompt.image = Image("prompt.png");
box.image = Image("box.png");
bullet.image = Image("bullet.png");
prompt.sprite = Sprite(prompt.image);
box.sprite = Sprite(box.image);
prompt.sprite.SetOpacity(0);
box.sprite.SetOpacity(0);
bullets = [];

fun hide_password() {
  prompt.sprite.SetOpacity(0);
  box.sprite.SetOpacity(0);
  for (i = 0; bullets[i]; i++)
    bullets[i].SetOpacity(0);
}

fun show_password(prompt_text, count) {
  top = logo.y + logo.image.GetHeight() + 40;
  prompt.sprite.SetPosition(Window.GetX() + screen_width / 2 - prompt.image.GetWidth() / 2, top, 2);
  box.x = Window.GetX() + screen_width / 2 - box.image.GetWidth() / 2;
  box.y = top + prompt.image.GetHeight() + 12;
  box.sprite.SetPosition(box.x, box.y, 2);
  prompt.sprite.SetOpacity(1);
  box.sprite.SetOpacity(1);
  room = Math.Int((box.image.GetWidth() - 24) / (bullet.image.GetWidth() + 6));
  for (i = 0; bullets[i]; i++)
    bullets[i].SetOpacity(0);
  for (i = 0; i < count && i < room; i++) {
    if (!bullets[i])
      bullets[i] = Sprite(bullet.image);
    bullets[i].SetPosition(box.x + 12 + i * (bullet.image.GetWidth() + 6), box.y + box.image.GetHeight() / 2 - bullet.image.GetHeight() / 2, 3);
    bullets[i].SetOpacity(1);
  }
}

Plymouth.SetDisplayPasswordFunction(show_password);
Plymouth.SetDisplayNormalFunction(hide_password);
RINGMEOW_SCRIPT
  base64 -d > "$theme/logo.png" <<'RINGMEOW_PNG'
iVBORw0KGgoAAAANSUhEUgAAAjAAAACWCAMAAAD39UKHAAABj1BMVEVHcEz///8As6T///8As6Ud
u6n///8ONFr///8As6QAtKUNNVsAtKUAtKX///8As6QAtKUAt6UAtKX///8AtKYAtKX///8AtKUA
tKX///8As6X///////8As6T///////////////////////////////////8AtKQAsqP///8ONFr/
//8FU2wBjY4ONFoNNFoDdH8ONFoLOl4FUGoDbnsOM1kCkI8OM1oONFoApp0Appz/tNwONFr///8B
tKUI8NwMOV0LPV8JQWIApJsDc34DbnsIRWQHSGUBiYwNNlsAppwDaXgBjY4BkZACfIMCgogEZHYC
eYIClJMBmZUCdoAEX3MChokBnZgFT2oHSmcEWnAEVm4BfoUGTGgFU2zq7vEBoJkAp50cP2Pz9vir
usfX3+XDztcBo5sBgIYtTm+Fmq1hepNSb4pHZYHf5ut5kKQ8W3qTprfM1963xdAH5dQIv7prhZsk
R2mfsL8JqasH0scQfoxNkp4jYXl+tLszboQPWnRmoawxgo8AGjdHcEwmfQAMAAAAhXRSTlMADkG/
gAmPwIDAUlPd89Ki6BKwFxwoqDPQZGEixY/Nm0FzVOAxt+5wmvUw2FW/8adVj7y/vxNVcdnp+f//
////////////////////////////////////////////////////////////////////////////
//////////////////8AX3j0lwAAGqFJREFUeNrsnetPGtsWwBHBigUVFAUVxfpA25Mam5y0HxhE
U23JvTl93Z62aVpueJ2AoIIianOT/umXee/X2mxHRqXdiy8yMwzI+rnee+vxQPL44fPn21vPHrgi
W9vbzx8+9kj5VeTx9ou0+/J066FffteSlmsyI7/wwZY/t9K3Kw8kMoOMy3YufevyTEYzAyr+7afp
O5EticxABi8v0nclOemXBpCXp+k7lOdSAQMmD++Ul3R6W6pgsHjJpe9YtmRRZpB4Sd+9SBsj4xdL
vlzunLXf7Mo45hcpv7idH30729GkffmKd5nMlQZEHrjtbf7ZseTqzR7cKZD1mIGQbdfDk/YOKrCZ
efGn1MYABDDu1+VwYHbO3mdl4CsdEkfe7xBytS+dksyoYTm4IonZuWQbmS2pkPsut9NB+vn2DQHN
1U+m95Im5nc0MI0q6+juX+0zFJl/WMBIE3PP5Vn/cakVFaXVYfsmzM5cfWFcIhOl+12z63sP6fBI
UeUISoTeIcicfZfVu9/cI1VbiiHn4DU/bMd09lOGvYMl/R3hzR0WTV6UCnriY7v937d2MPPBJuYr
lVlLpdxn6W/XsakgUrCPv9ThuDywDpzBXkn6pN/FI3VaKC/KoX3GwuPqhxn9XlqHdmW1d3DkeR95
OcljvCglOzdCM6PXZPU3Qy48kWq5v8LrOxZqlcpprSrMSxHnRcnbMQtWfml/04/+2zzwN9GBlGoZ
yJjXjF9LJ854UZSGdfID3ns0/NLf5gEiVZJqub8CNh5zddS5VK/tj1RpQvMNO5f60U/sMEaW7u6v
gI2kAm4watnr86IcYTXel5eoW9rFOLrEbibbSQOYVR8Tyi/WuOU6lJeS9VrCMO2+tIu8V9rc3YEZ
3HyXwAyGgAgcUfai1QAvzqL5dJesC7DYaw/GXB3YBZquxZGFmMEG5oThYZQm5JdKOC/Wq0uMMYcr
vP5i+qmPEpiBBqbGAkYpsxOmc8Rz6dW6MhnEfGm/M3+8xOov2SvaxEhgBg+YlsIW1MlU643jWlds
+3JkFHdzJm/mjMMPrTHwilV/2Tee7EtgBhiYggJJSesQnZyXynTdpVUgPZoB0Bdz9tvGR3t+gGRK
bQnMAANTB4FR8of1EvtMGek25rFKzF9W3PIZC321bPqj8eSrBGZwgbG7zkdlRVCKVToMbunP9ski
bwYt8V6RtZh+AzOUTA5JVbsKjEVJvpo+aYoBc86Kg420G+klvUfrL5ofemew5BIwyRn1g8wkpbLd
A6aDjyh0SgK8VPBKnnHUSKv+gxDzCQ1jviLDD2/dAGZozfyAcaltt4DJHVphidmIzLPjmVZFk3K+
WKkyC3+m2dndtxsDr5FQ9xOSaH9wA5gF+9M+kup2y8KYlVrl2LI5pyQrpeMGr1lwQZXuvpmNozM1
8v2M+KF3RJ7EBSY+ypI4EKWMIh95c0rq2yVgrL6AvVYkhzWXmj1HHs5xE4WNM7SRuFf1Q3tEEMMD
Zg30ievDI1ScMrSJXjEi9e0OMGYAopxiqbZVeClX0z0Xp1Tpwd50+i0SrewjfqiNtwc4wMT5gdTK
KG5FHuFnpb5dAcYehcGbhw1GvQUWI+qpY3d+aZuYXfvHnBHE/OgNzFrP4HtmHvBIXZE+yR0L06Q9
EjLyUOkITeCV7F4kvVHMrvXjGbLf0KfewCz0Ttc2l+3LR/BT81LhrgBTooZykUi2KbhC6Zjh1axx
hp/dC4yxTXXA9zVeuuMAsyhSERoeYluYdalvd4BpgdMJjXOxAV81r6qwrJQxDv7ZagloFubVmahL
GheqIa5ZRTtFBr23AAyVVDtbBVljFPT0VnXbnnPQIXmDTfbeGBhlhmWRZFrtEjBWklS/6bJ8nRh8
7Go/c/XJIONHu/2vtPXja5HWgCAwVpFuVZGFO9eBOQFGch1sE1NkhDG5nik5B5gngsCsD1GJ9ajU
tkvAWI2BPmwsVAQmNd0Gxo5XHukvGZf2xTVgalCS5IQYcoFSP4EZtoTBkR2wrMZHl5NS1e4BY5Zh
Wn3ZXogOnxvNSoW7AlcQmCXk+PwymXBLD3RrwJSYAwtO5YKInxvGrM1FtZ/AqL5n/dcquoS9XYmK
XDnrHUv5fHNjs3cEzKnCrLk5lILWIzgq0OtXLjo3A4Ysq6ziJmZV8CuYii91ndraKP/6qaTaJk/a
FyWNPjnk7MJjG7FMKBjb8BLH5yKBQCAxFuYi4JsIZXSJ+by8K/1jiWDGkoBv+g6Aget2jqSOhTHo
coTi8bWBWeHV4ZZZmbWhWLtf8EgPe9b08/NLtk0agVoHyRHrfTeN141QHyOqgqCyoD4Zi9lanJyz
aUkFbOWOAe82nUIQ0G6QAA3N3GSGEOy2iYAhEerNoj5Dphm06i+aiIoBU+4vMIZT6rBW4JaNmZqc
/jDEKTB+zCkt44pdHCKp6lqL+Rmi4McyM3EipFbBQtvguo2Zs1QW8YQDuBIjhjlJhbDDMRYy4USG
IRMsyxEmyTJua5mkCeRoAn9tyjoRIj7FrM1gKCoETL7PwOjr+muMJf6qXypYnJiSdQoM3sseJXoD
M2SzYNgzv04lV1SsnFxhVHkeoV3NYe06RHc+6s8+qOrbH6B0G6A0Ep3MMCVEw+UNZQCJ6Hj5sYNY
hDON3hrzjmH0rhNCwBT7DIxuVmrAgsp8XWUkl0XEMTAjVCUG7T5S7cg4t6vAcnN2mwH5eVG7MMOV
LjEMXrreJgr+eZOSIn5ZH+ftQl4amA3wxXOYk8OAFgJG6WvQa0zwaUM0tIHRBs2zhAgCsyQADHpE
80kz4n0oVZYEaoSLtHJYxESYx3FiYKOhGi7sd03w30+DAEM0iL4a82UR9EyEBykfmKbjMLdUOT0+
wYox5Q5rDxFzpyqTlF1dHAMzQzmXJRKY3hNYCjxPwwEmnHEoQcQhzIa4l6bEedHxmoN8UhS/FvkI
/hBwQgCYhiNask3DjJSReb1yFYuOyCW2Jik3BWaF0rsTYDatZCmuCAMz7RQYJE6YDvW4dIztOEAb
g8UjqIXygSSOgaanZwzjrNBbR6A4LfA3KbKk3h9gknRaTQEzfI3hiKnN2wAmYzmlQK8rrawlKnJf
L54moT6JyK6QUGUCDG5gYI6obXav2wmwsmasNJfNQ1950yBlT33s7TkEZuoJPY9JAbMggsAUw8O5
B0yC9cfNloAoWlp4FCZuafkkL3mpnbT38EicOsyR8yIdsstdQcTAKBWNE0ucATO0yFgi4AyYZVbl
mA9M1Dkwk0b0QCZIoUAgEKOthhhaug/ys6PmDWaITKEU8VwHGCfjdlXDm1WOG/VanoiDYAOjlFFc
9g6c9JL88RWW0md6A7O+sMIe8aQNzMLw8KIoMBGfL8bEIxALMSlIZVhVvVk8uYqwDUwkNeb1zk0Q
yIXCeM4TY5oRzCclengkDjAFB8BUzFqcVqQroRYmxzEwSstiRXv8IQbMIrLycWmT7VYoYAiFb46s
4v0B/ajm4Ygbjse1G0yNbAoAo1dmvVQldlKLL+dCjL/8INNPkeZE9RKzxE03TI9Cpu4pIjieBjyS
7XyCPTwSHMPAVbtCo1HlOKSi3Zg+qXXsMbscbGCU070DVASB4cqSRwSYlSlqMM+ibZR5QxWZxZ5p
tanuMGFkAoYOpuk6iBfIhwhi5qiUOugFq3lBIktOAR7JMiaz/KodG5gOL+Q9aerdw9MGNBfBHATu
8nLO0W7NhuVV9/HHzWd6zdSYD8zKPJBhrVLOawlsQTAKdwGg4GEX4aOUq0jABbMIARdG2yTeZSJL
LxsMnxQCo2lfL4/kAXfoZY4eVCvcXVhbgGVSa//ZFke99YNXqPQBmLgHAGacdRVVo+um5H7cH+Fd
znE+MFEgTUU42CDz3SAdBrMi0RABG9Uf9OFv6KV9EjNk1rGL9fJIHmi64Yj33wegSvA5sQ2VhYva
KeKp9zOKy5c+ADPsEQEGW2s9T5CU5A3XzHOBCUL+BFHuLHE9lpYHvJrMGuNRXtxozMH9AlLpEYKB
FFgkTlF2LyI4D9MB2wJU1Eo1mxrHHYiXbJGzF5HGiS03BmZ8SAgYvDO9iadYy5yOJO6UKGDQrzrK
LndgzcpJdiAKVXsTYKeZckpBwuIEGFU75IwPCqN4wBxCIcwh979PgMvZckaXqALr91jD5Jv5+HZT
YBaHPELAJMESzzLhoqjdq+I8YNChgDBk5CdxYFKiwKSwkGaCMYOHhihkFOWncyzks6HpesgvCMwF
sCTJrLEo5VKt1GKv1mdHL3pX8RBW8M8uLajcEJjhIQ8MzBPQz4zjwKxxV/EnecCggwR+Ql0QMD5R
YHyYWlmBaQR3gjHCbPjA1tN0b4/kAUKYPLilVLNj/PMtlZ98thcuObsLDe6teKpC8ll9GHIjYNbj
UP96igQGx2ARBwZrOlHbW63eGJggDkxCHJgYNBXFKL55CUDIoAY7k+rtkTzAvF0LWD+bbyD/ry1/
VBfixegT7YG7i1uk9AGYJXwB9RLJxzgIzAIODJZVexwDgw1WeWBgNvoHTAoHBk+qMDNClOkCENw8
YLLAsF3T2IT1GovxdV7MruLeXpW95W/RAuW7+ujKTYAhhvgpYBbB/YUWOBZmyrFLEgUmIR70XtPC
4CbFi8bEY6j3mhPxSBQwuSoQzba4q/ML9Yuikj8Bwhejs3jwv/+3d+ZPTSRtHJ8AiSSCAcJ9LKeI
S73quodKGUoXUDl8vXXxihAIcoUjVTFVopT85ZuZ7ulrnu7pCXFrCP2k/EVqlzL9qe/z9HM1eFMq
OaywpgnMuNP9LxSHRqsFzOW0ao5fGfQOVACMbgxTjkW7fRxHmwAM52mS7DhDlKWnrVfDI1mSSfwt
sMAkm2zbyXmbgNnoBfPy4EEJAuYYY/Lu4ztsmsAMgk0IMTUw/brAdKZVrTed1QamV4+Xpg7+LtMA
fEctggK1y/squBtVXJ46VACzC5eq5w/k5YJt9qkkGS9O2h8CJmezwlswYPquKgbYYipgIipgGlXb
8VLpagPDJfjiDTJrFcIdoN6T8GR+2iTAdAmJaPV1XQLMjqS3YXUtt+XTBJNZFXi5T3hxcHn4MA8A
c+Ji8paYJjCuljQCtcAKgKnngRlSzRJ0VhWYZjHBF1cOH16ZVgYxcU/OOSHvw0n4NoPqKQzIxrxP
W+YOxAuVl4fLUIPDOs9KJcCIbZeNVQEmJe0MF3t9+ysKeruFv2+RpYS9c7RKthKAUDTLO/3gHzXr
j8qiGKYUcFStxEUwlJe/WX0BY94jQsurt6+wBQUmNS51SoOVAdPjvZANS2dP9IGJKoBJTsvHFAVr
VtSU66AfJmUeSXadT2oDg29JipGkzV3bxBTvboG+rsXwwuDycBkqDuQRK7xpAkOVROhmmYyACpMK
BsywZAHwkNi0168qDWgD0ws04TG60ZCQjA7xrRC9YK8u2D/a5JUr6a9XKMyqapfQl2IpA6yEh6pH
7O0I1RbBjrsfPC1PnU9gYOQ3pQDAXBaA8c4M/BJrHOz3ThJUB5h2xWSsM6vdJunBY+ZtW5PT02Ay
pVvee94k7zIOkOkFGjRX9wo0Vbu2qcuLKy/LxxAveYoKY0FdkmVFZE7pFMDoTbFVDRjROUzQSiWe
4SfH72kXj/d2tVodiWSzTCgaZB4J/tFEEGBy4BDbPvNkUm77nq6+EHe0/AFM8x55YLHtRmBgpE5p
UAVMVArMCNTU+5OBEdMlzRMJuykmQUf7B8B7kty64TiZb9rpCOSRLNnCMv6aRF/YyhSKm/7dDAAv
4LvGhxwti65VAIw40TioozCWGhjxvq7s1jo9MBrVgSsyiZmWR7Uyx9Mgd1ctgRYK7XjXle1libZo
db8AvMAdvSceVioGRpK+U84l+QETmfxPgYk2aRSSpH3/8gE5eLS2Q+6uGgIBg18gpkHMPnYm2YNN
ZnLgizYvdrPLMVhFWoNomVucqwQYcQ663qswgYGxxq7+J8C4WY+OZm0no1F66o7K+rj4NtJWOUt6
Pb05vuWu6BmUXi3myGOOGrx8WP4AVx2zLxlaypwQqwgY0Sn1VAEYvWn8qgHjP9HYZGnPYTe1SyuS
gookpaGPHjBFLhOD254y27QPpnz6hX15e51XX77lwS/6O6WFtxuBr9WAU0KDJjExxu0XxtVgYIb8
9jdcrSYwLZaucNDrSzSuObcvYbELHkrw80gQMKtc9yXSmzUiL/ZzodltqExA+1+YaoDde/kNHmFb
99AyOzfrWGXAgE5pUBQUBphxDWCssVFwv0NMHKyVAtMcBBif+w/bpBJtU85rdyjTw/x2oRZ9j6TY
07vHzM0WaQnSDn03Ff27fP5FoS/ZE5aWWdY0gRlW7hNCP4+JwNRrAcMUFyLD494Vd1ZVgWFPr6tJ
b6GQWo7avMMESXmmZULOkhYwqP6I+3XLwNDGKKfKuKe6IQH6AvOS/uGl5eXsS8cUwFyWN9d5akq2
U2LyM5MiVJP8fz0sa96MDHO3pauNEf7G3SkCkJAUj7slBxiXNszBCV0Cl6Q9twXKo9RNS4vcCX2P
BL+XxK5v2CkUNrnGl22/GzWjLwpeDhd5Wl669uzlMwUwY5I2BtApXeIkaVjM8AkKxWSL6z2/NtaP
fjreiUbyYx5guiSVO2YNGXdKzHYo4Xw7oFphCzi4moCQaYNr3YodrHHdkFcCTFFsb6EZmsyuj744
wBBe/jmWjOBnvzK0YFKIKYCxRq5656JhlUBI9I1yKzyYqMbTRUd2z/fDL3H1DfVFoIL1IFMnborH
xby6uxizSegxqcOH3extaWkf4B1TXL4NPCHs+OiWLoGOIs/THY97VkpHkypn5g8M3kEl9DjYzxDn
N5UDSDwvZWCKsnnHHwQXFpb/I1MBY5XDixH7ZXP4YXN+q+54+eRT+CV0yoX4F9z/nVsaLrdf5Nf7
6lhrXYO9WbwtOaBeHW/j1etu7m5ItFo/2ZRNlzuivuS/6PDyt5t/+ViSjiJhXLAPoqyU7b0aGD8b
6RyXX6SqZal0+uf/klCaBIBDj1Paz4KT9nAA49QDPhznZbzkZ6m6MLS8R/b5RpX+cX1DP+tra1SO
FJxDYPCbIzk+EN5R15Du729t7dP+F+mkYzrz1UuLQ8r7z47dCNVXlPK+P8B3U6QMMCTBW2IdUknN
S9ERlAMcwByvS3nJHmFeXFocWGx74tjrMAETqS/fx0RkuB7N8/UatnQ9Mz7vPRrVrN9T8bLqdkAc
frMzMAeK2gvmxVUXBMsTYq+f/BWiLwgl+mIR+V2s0wDDPoTlpl1KGWWTHTMGm93aPlDss0v/cOUF
iwul5TW2EAHjBiuj9FaWEqqcIwYYrkqt8Xj1/Hwxo7usMF1gvZGNCw/Lo/InPMCwM/edPUOR1NiI
uHt+PGqA4fZ7+C/svbda0sYl/R17I1ddGFoeuRYaYCKj/v+gc/YYqQqEgqcTBtaXzXV9XtZYb4Rw
wbpCbCk8wOg8TJAywJDStDslkFG9azK/kw2sLw4vKHbhtGUJWViAGdLeMm+AQcTkNJbZbaWD8OLq
C6suLCuhAkbjsYF6ywDDiMe9AsnNSmLf+bV0JfpCeeFoeYwsNC7J9yWLSxEDDJjAs7O++zrPl2jp
C4peXHVZesTR8vh5eIDp8wl6J1OWAUa+zBlq5C1o42Lnd0FeGFieIwvPtVpNTP250xcNYMiUCfzC
gPYFKX/i4YV4I4aVkAEjPsKk2HVlgAHcUvnCdLALvd7ma4fPIF6WBFxeIAtTacAakYjMpTHLACMT
GW5RR6bEbA7SBOb7nMiLV10cVp6HDhjL6gFWd44OW5YBRlEn4FP/2cO1rR27mWr+UAeXzBHLyxOB
F1ZbXryx//wVtm9pLMb1M4x3Dlnn1a7pLpkq5qGnKeZ1sjCHX2X6gnGhtLxxrC6EX9RQT2PMWfPa
2DNmnWO7HeDBWHGD1Je783hhlY87mpslwMh5eYPt06dPHZaxsNqFQG+AbnGeac9u5fWrO66foPZd
Ly+PGV6QtnzC1mrOJbR2PeAzoPtbVGcydiPMF3Vjw/fFOVdgcABDrkeMvFBaNso2ZY4lvPZb8Kdj
722XcDyzZ3dm7qqil5NFBIzrkDh9YbwRpWVmY+aOOZbw2q27lVlxzZ6hvW9PCkhf/1w/WvTwQgSG
8oLVZWMD87IRN8cSXvv17ilsEw0jwTel/JGz/IUJYBiHRPUFeSOXlfJnZmbCHEst3KvBajaaRdqD
1OWVsy2IE5jPKMHL6guSF4cX1z7VmVOpoahXnBZwph13hCRN7sjZdsh5JHJDcgNeGr1gdZlZcD53
ouZUQmwXT8cLnnZc3qJF7cMfT9+i7ZjYIwkRL8cLdkeOvpRpKdtG0hxKmO3PU/Ayz0zHftwr5HK5
wsHRN/utCYcX4pFQBAPxgtwRUZcF+0/CHEqo7WYVFMZdH2S/rYZ4IQJDgGEjXhTAuPqCQpcFbFPG
I9WoT+I3TtnAOG/xOY/Z4AiG8Ug0gvHwQvXFNuORwm4XTg8M2R/0z8ePRGFAgVligSH6skBtqt2c
SI2mYkRgbF6IwLzCEQwGxs7BCBEMFhj3boRwWVkYMAdSq1EMBoZ6pA+cR2KSMG4OhkQwL4jA8Pqy
sjJlCo81KzEkCwN7pKewR+IdEo5fsLqsrKw0mOOo1eQd55EeqEMYVBXgr0hufpeqS9lM0u5s5GJu
n0JhqEdigBGydl6P5AgMvR+tIF6mTFXgjDila9W4JMEhjHhHIh6JuyE5vKz0mqOoZWKELAwG5h3J
wpCYl7kjYY/kRjDu/QjxYgKYWk7fCQqzTG/VNISZBUMY4pEEfTFtDWfJbp06zwsA47gkWkfi7tTM
DQlFMHET8Na0V1LdqrmYV7xUszkY5oZk/FFt35U8CuMIDKswsiyMG/IyClO+H5ka9dmz6PXKb9WA
wszxCvNIBGaDiWDumFGksxn63j5F3o4LYZ560nacwrB3pJWFqQETvpxVkbl1LWhDLxfzehXmGVUY
JgvDhTBJU6A+y5HM9eopjDsv8FlwSUydemEh3mW+9DN+Xbp1oWKF8ebtmN4GojCkE2bhzoQpBtSE
zFy8fq3iygCrMMy8gEdhNuJXTKhbS9D8evHWbzcvKOwmst/tD2d//P4Htf/ZH8EmGnrrTOByFu1f
bl/WpJAiBFQAAAAASUVORK5CYII=
RINGMEOW_PNG
  base64 -d > "$theme/prompt.png" <<'RINGMEOW_PNG'
iVBORw0KGgoAAAANSUhEUgAAAT4AAAAmCAMAAABqFAdAAAAAY1BMVEVHcEz/////////////////
////////////////////////////////////////////////////////////////////////////
//////////////////////////////////80LMUcAAAAIHRSTlMAjr2EsvfOUDB0BllBE6CV++rY
JvGlZODHDRxtfDlJq48cRYkAAAZvSURBVGje7VnZutsoDI7xjje8xPui93/KAQTYJE7OSTvtN51a
N4ljIaQfreR2u+iiiy666KKLLrroop+kpCcfroj6vuYfQ9+v/4K0X0dF7+wPLuxUnFoVph9AYJhj
8D9UKwWI+EcGkDy9+1zaryMC3gfw3SH4vuid+e+Brw0VRf8F+GgYjn8UfPU3Efk98J3SHwPfEIbZ
LQvdFn8dQwLV7pl0ad1EO8cSLuIHp9Vrj8zS4Dpxk2yXna3xvGYnGVMKffK+dXLndrHhy8JjKpbK
jonb7rhHSewmB4u4wm67Doo/iZ0Y364hMqVhSJVgZKLp5Br/r8NViHRduXp1p5S+hy8CSAuZCT0h
I9F5MZcFsNzf3G4ekLQTj6Y+Hpi5wRkR35lD8S11GT4PNniZJ9fcH3Jf0qGsJj3AN1ZQLpay6x1V
wlNZ1aIq0dUcn9ksbW3wqaTChzbJ4XN7xecETOqZIE8+6GMbhYiGfw/lmzL9Cr4Nuq0IAHrx6ARQ
OpyEPjmIN8SHpkb4gpKRghhpR2a+MYEgz7k9WOczLjG451wZOxkMFQAptgo8C77FB7/PC6+CcIcv
KqGrbWU9qLhKHLAMza1ILjQEGRIZ352/9gJWyJfQkOJOSqDC7lJlDJCutQFRcNjyuBV9fu8EvtJ4
VvavSseAGsE24IvUTmchwCxOqK5QgCfO4nXu49wCHQKNPMkCmlA6iA/xcYkLvoCLCi86wFdAiT4e
RQa+tIEgezhruAuVEh9BWGrt0OUgw4FhD5kJPQMgGAgr/1hwNxc66Sa3TgqIGPRiYcuwDRFWTCih
ASL2Tkt41bhEqFEnN6Eluo1BhHYYwfLIMoRvelM6VHRwgSEqpnLkbLkfVwul8v2O8BG92Z77Qh+I
HfgRBqIMjOYI7MDkpjNUhx8baK2nWG4zMRG1NToL4SlHGcKioxU3B9io1P8CPldXmM1CZOWJRi0q
pXIeNPQdfOlRT+5kVNvMDssSU28dC77NClMB38Rge9gv0plBfLO6xUqe7KS974YO5h3Q9wQKlAFP
KqHYQKQ3anrfCGNntyLQoPGTeZ/7lB45erVBhAd/oqK8khB71tk+wzdoSxwJR6VzhFFJ8d2M/AN8
HFZ/aw8zjGOgspTV/g+YEoY56HzpC4K55l/JpOsuT91lkURGZCNcIuBpwlFgCnmtcU6VLkftMc5+
Cu8rr94tsBBxDn4Kd6y83+n7KqlIf1x9iHkHUzim1mPljWWh67BuxwBWzOzKhrejebVoDcqg71VK
wErc3CUGQy43Dya9duG7F3zfQCyfUQV9YOhtMTCVucBk7P5H4fMdQ8nn8HX76uUb8N2yua9EDzKi
tBzD6S18tIKuzdB6lVFbEujuh6Pr9OJQNrVi5lqFPIBZpgrJCXzKCh7lPwlfiwXjmD0+gC9/jnQd
svQseJU2BZOOLqQ5JiufBC+V3/bBpTxUniwuVTmUdc9TEcpblYGxQeCRzHiI9XPw+iZkix8K3lwj
sjzO8ifw5S/hm00utGk1Ur3TK4NC5nQpzX261IhMRCeyrk2SGYUcC3ciAtWQqgIT+KFM7y4Unmmi
9+YitqzotWURfAQf74zMtgH9Ar6d+RG+0T+/0OH9CkoZ2Sl82N6itBlzrqWsaieI7GASHSCFDV9q
wafGBu5qvfTnFKpGebGnG5eNjxuWFbEWkcOrtjk9g681AbLocW2Ig/Ecvp35ET5hO5aB0SEP0VuI
xiuw4SOOPNWlO+agvQ3b4Qs4Hy0w6momu+iBd20SviKXJo9EnEEdTNL/eYs9qyhUrZgo1ehDvDsV
8kSiKGwreNfbCWEzY6/6vuAMvqw0M68rp55NGPoCvp35CT7KJ6HOKzwxR1lrNl4r74T5sQWfYPMK
Xq/lgKilcaw9asEX+4zcSw2rGCtzjw8IWDr4JFMSOcMl0ttYkN95OQp0q62kCs12OHwpzwxtxoNL
YD2fQT3yEXy3Mee+jbGQVjiABy49h29nfoKP247TuN+39ppZ/F6u9pVBjt0b2xbLDO7ehFqZZhUn
1qiiPOItRT4gfBOeJvRCYqZ6p6YYd1l6kDCh/nRlYDar5XqPkpMO6tu38Yk7LfQHF4vrrvbkTo+G
bvIkc0hnZ16H99qIs6aJG+6r19hts+NdmLPfmWWh68RfaW9dWNlUz1P0f/o/KrIGmIsu+C74Lvj+
Dhodp75QuOiiiy76jfQPC9y/6CkXj6EAAAAASUVORK5CYII=
RINGMEOW_PNG
  base64 -d > "$theme/box.png" <<'RINGMEOW_PNG'
iVBORw0KGgoAAAANSUhEUgAAAWgAAAAuCAMAAAAyTXMiAAAASFBMVEVHcEwA9uAH8NwG8d0H8NwH
8t0H8NwH8NwH8dwF890H8NwI8NwGHTYI8NwFQlIH69gFYWwFMUUG0cQHx7wGjY8GgYQFJDsGe4AV
44sjAAAADHRSTlMAErla2kWu9Gwih8LISc+bAAABMUlEQVR42u3bu7LCMAyEYce5hyMwucD7v+mR
CDDQZ6n+rZL2G4/sYpXSnmromt7Ioembrq7SZ6oJZBX29EHdwqykbl/OQ/wua7n+kUNzLesStsPu
XPvn5Q6LJtvFeetwHv1jPiOiynl24NGhOz/POCul/Ux3/uBwb+aGNHcnruImXLDQZon78GRWoNCm
mJ2SP6GZ0Oop7Y/p5PPjBoX4Pf2ERkIdRwYaaKAJ0EADDTTQQBOggQYaaKCBJkADDTTQQANNgAYa
aCB+Ad2bUdcV51E3aGgqyVPMmiiTblBos0WddDCbqSpJc5uj5Bg99BUMZda9iZ4pomsTRfTMaoXe
2QdHP76XhbgQVRfhe1mI9Tfd+/l7/Y2Fzl8tdPqcznioksevbfB2yizdH790n6fXcf4Hhw4MomE/
H7MAAAAASUVORK5CYII=
RINGMEOW_PNG
  base64 -d > "$theme/bullet.png" <<'RINGMEOW_PNG'
iVBORw0KGgoAAAANSUhEUgAAAA4AAAAOBAMAAADtZjDiAAAAKlBMVEVHcEz/////////////////
//////////////////////////////////+LBpLMAAAADXRSTlMA6+RIuRCBUIggqHARxx3nMgAA
AE1JREFUCNdjYGBNEXQLYGBgMLp7964yAwPzXRAwYDgEpnUY9oLp2wxrwfQtBl0wfYlBFkxfZPAF
01cYesH0DYaJYFqSgR1MF8DNhdoDAFc9PPeb/d30AAAAAElFTkSuQmCC
RINGMEOW_PNG
  chmod 0644 "$theme"/*
}

# Install whichever of Plymouth and its font settings are missing, and note
# them, so turning the logo off removes just what was added.
install_missing() {
  missing=
  for package in plymouth fontconfig; do
    dpkg-query -W -f='${db:Status-Status}' "$package" 2>/dev/null | grep -qx installed && continue
    missing="$missing $package"
    grep -qsx "$package" "$state/packages" || printf '%s\n' "$package" >> "$state/packages"
  done
  [ -n "$missing" ] || return 0
  # shellcheck disable=SC2086
  if ! apt-get -o DPkg::Lock::Timeout=600 install -y --no-install-recommends $missing >/dev/null 2>&1; then
    apt-get -o DPkg::Lock::Timeout=600 update >/dev/null 2>&1
    # shellcheck disable=SC2086
    apt-get -o DPkg::Lock::Timeout=600 install -y --no-install-recommends $missing >/dev/null 2>&1 || return 1
  fi
}
# Write plymouthd.conf from FILE with Theme=ringmeow in its [Daemon] part.
choose_theme_in() {
  awk 'BEGIN { done = 0 }
    /^\[/ { if (daemon && !done) { print "Theme=ringmeow"; done = 1 } daemon = ($0 == "[Daemon]") }
    daemon && /^[[:space:]]*Theme[[:space:]]*=/ { if (!done) { print "Theme=ringmeow"; done = 1 } next }
    { print }
    END { if (!done) { if (!daemon) print "[Daemon]"; print "Theme=ringmeow" } }' "$1" > "$conf.ringmeow-new" &&
    mv -f "$conf.ringmeow-new" "$conf"
}
theme_chosen() {
  [ -f "$conf" ] && awk '/^\[/ { daemon = ($0 == "[Daemon]") }
    daemon && /^[[:space:]]*Theme[[:space:]]*=/ { sub(/^[^=]*=[[:space:]]*/, ""); sub(/[[:space:]]*$/, ""); theme = $0 }
    END { exit !(theme == "ringmeow") }' "$conf"
}
# Ubuntu chooses the start-up theme with update-alternatives instead.
uses_alternative() {
  grep -qs 'default.plymouth' /usr/share/initramfs-tools/hooks/plymouth && command -v update-alternatives >/dev/null 2>&1
}
choose_alternative() {
  update-alternatives --install /usr/share/plymouth/themes/default.plymouth default.plymouth "$theme/ringmeow.plymouth" 300 >/dev/null 2>&1 &&
    update-alternatives --set default.plymouth "$theme/ringmeow.plymouth" >/dev/null 2>&1
}
write_grub_cfg() {
  mkdir -p "${grub_cfg%/*}" &&
    printf '# Ringmeow start-up logo (turn it off from the Ringmeow setup menu)\nGRUB_CMDLINE_LINUX_DEFAULT="$GRUB_CMDLINE_LINUX_DEFAULT quiet splash"\n' > "$grub_cfg"
}
# Put the computer back as it was. The backups in $state are deleted only when
# every step worked; otherwise they are kept, marked restore-failed (refresh
# then leaves the logo alone) and turning it off again retries.
turn_off() {
  ok=yes
  method=$(cat "$state/method" 2>/dev/null || :)
  if [ "$method" = pi ] && [ -f "$state/cmdline-file" ] && [ -f "$state/added-words" ]; then
    file=$(cat "$state/cmdline-file")
    if [ ! -f "$file" ]; then
      # A firmware update can move it between /boot and /boot/firmware.
      for moved in /boot/firmware/cmdline.txt /boot/cmdline.txt; do
        if [ -f "$moved" ]; then file=$moved; break; fi
      done
    fi
    if [ ! -f "$file" ]; then
      say "Could not find the kernel command line to restore; the copy from before is kept in $state/cmdline.txt." >&2
      ok=no
    else
      line=$(head -n 1 "$file")
      for word in $(cat "$state/added-words"); do
        line=$(printf ' %s \n' "$line" | sed "s/ $word / /" | sed 's/^ *//;s/ *$//')
      done
      if ! write_cmdline "$file" "$line"; then
        say "Could not restore $file; the copy from before is kept in $state/cmdline.txt." >&2
        ok=no
      fi
    fi
  fi
  if [ -f "$grub_cfg" ] || [ -f "$state/grub-pending" ]; then
    if rm -f "$grub_cfg" && update-grub >/dev/null 2>&1; then
      rm -f "$state/grub-pending"
    else
      mkdir -p "$state" && : > "$state/grub-pending"
      say 'Could not update GRUB; run sudo update-grub.' >&2
      ok=no
    fi
  fi
  if [ -f "$state/plymouthd.conf" ]; then
    cp -p "$state/plymouthd.conf" "$conf" || { say "Could not restore $conf; the copy from before is kept in $state/plymouthd.conf." >&2; ok=no; }
  elif [ -f "$state/on" ] || [ -f "$state/conf-created" ]; then
    rm -f "$conf" || { say "Could not remove $conf." >&2; ok=no; }
  fi
  if [ -f "$state/alternative" ]; then
    # Removing an entry that is already gone is not an error; one that is
    # still listed afterwards is.
    update-alternatives --remove default.plymouth "$theme/ringmeow.plymouth" >/dev/null 2>&1 || :
    if update-alternatives --query default.plymouth 2>/dev/null | grep -qxF "Alternative: $theme/ringmeow.plymouth"; then
      say 'Could not remove the Ringmeow start-up theme from the theme choices.' >&2
      ok=no
    fi
    before=$(cat "$state/alternative-before" 2>/dev/null || :)
    if [ -n "$before" ] && [ -f "$before" ] &&
       ! update-alternatives --set default.plymouth "$before" >/dev/null 2>&1; then
      say "Could not choose the start-up theme from before ($before) again." >&2
      ok=no
    fi
  fi
  rm -rf "$theme" || { say "Could not remove $theme." >&2; ok=no; }
  packages=$(cat "$state/packages" 2>/dev/null || :)
  # Remove what was added only if nothing else would go with it.
  # shellcheck disable=SC2086 # one word per package
  if [ -n "$packages" ] &&
     [ "$(apt-get -s remove $packages 2>/dev/null | grep -c '^Remv ')" = "$(printf '%s\n' $packages | wc -l)" ]; then
    # Best effort: packages left installed do not show the logo or change
    # how the computer starts, so this does not keep the backups.
    # shellcheck disable=SC2086
    apt-get -o DPkg::Lock::Timeout=600 remove -y $packages >/dev/null 2>&1 ||
      say "Could not remove $packages, which were added for the logo; they are harmless and can be removed with apt." >&2
  fi
  if dpkg-query -W -f='${db:Status-Status}' plymouth 2>/dev/null | grep -qx installed; then
    rebuild || { say 'Could not rebuild the start-up files (initramfs).' >&2; ok=no; }
  fi
  if [ "$ok" = yes ]; then
    rm -rf "$state"
    return 0
  fi
  mkdir -p "$state" && : > "$state/restore-failed"
  say "Not everything could be put back. The copies from before are kept in $state; turning the start-up logo off again (main menu option 12) tries once more." >&2
  return 1
}

fail() {
  say "$*" >&2
  if turn_off; then
    say 'The start-up logo was not added, and nothing was changed.' >&2
  else
    say 'The start-up logo was not added.' >&2
  fi
  exit 1
}

turn_on() {
  method=$1
  if [ -f "$state/restore-failed" ]; then
    turn_off || { say 'Taking away the earlier start-up logo has not finished, so it was not added again.' >&2; exit 1; }
  fi
  if [ -f "$state/on" ]; then say 'The Ringmeow start-up logo is already on.'; return 0; fi
  rm -rf "$state"
  mkdir -p "$state" && printf '%s\n' "$method" > "$state/method" || exit 1
  # Plymouth draws the start-up screen; its initramfs hook also needs the
  # font settings. Only packages that were missing are installed and noted,
  # so turning the logo off removes just those.
  install_missing || fail 'Could not install Plymouth, the start-up screen program.'
  script_support=
  for plugin in /usr/lib/*/plymouth/script.so /usr/lib/plymouth/script.so; do
    [ -e "$plugin" ] && script_support=yes
  done
  [ -n "$script_support" ] || fail 'This Plymouth has no script support.'
  theme_files || fail 'Could not write the logo files.'
  if [ -f "$conf" ]; then
    cp -p "$conf" "$state/plymouthd.conf" || fail "Could not back up $conf."
    choose_theme_in "$state/plymouthd.conf" || fail "Could not update $conf."
  else
    mkdir -p "${conf%/*}" && : > "$state/conf-created" && printf '[Daemon]\nTheme=ringmeow\n' > "$conf" || fail "Could not write $conf."
  fi
  # Ubuntu chooses the start-up theme with update-alternatives instead.
  if uses_alternative; then
    update-alternatives --query default.plymouth 2>/dev/null | sed -n 's/^Value: //p' > "$state/alternative-before"
    : > "$state/alternative"
    choose_alternative || fail 'Could not choose the Ringmeow start-up theme.'
  fi
  case "$method" in
    pi)
      file=$2
      [ "$(wc -l < "$file")" -le 1 ] || fail "$file has more than one line; leaving it alone."
      line=$(head -n 1 "$file")
      case "$line" in *root=*) ;; *) fail "$file does not look like a kernel command line; leaving it alone." ;; esac
      cp -p "$file" "$state/cmdline.txt" && printf '%s\n' "$file" > "$state/cmdline-file" || fail "Could not back up $file."
      added=
      for word in $words; do
        case " $line " in *" $word "*) ;; *) line="$line $word"; added="$added $word" ;; esac
      done
      printf '%s\n' "$added" > "$state/added-words"
      write_cmdline "$file" "$line" || fail "Could not update $file."
      ;;
    grub)
      write_grub_cfg || fail "Could not write $grub_cfg."
      update-grub >/dev/null 2>&1 || fail 'Could not update GRUB.'
      ;;
    *) fail 'Unknown start-up method.' ;;
  esac
  rebuild || fail 'Could not rebuild the start-up files (initramfs).'
  : > "$state/on"
}

# When the logo is on, put back anything a system upgrade took away (the
# Plymouth package, the theme choice, the boot setting) and bring the logo
# files up to date with this setup script. Rebuilds the start-up files only
# if something changed. The backups from when the logo was first added are
# kept, so turning it off still restores the computer as it was.
# Arguments: the start-up method as found now (pi CMDLINE, or grub).
refresh() {
  [ -f "$state/on" ] || return 0
  [ ! -f "$state/restore-failed" ] || return 0
  repaired=
  changed=
  if ! dpkg-query -W -f='${db:Status-Status}' plymouth 2>/dev/null | grep -qx installed; then
    install_missing || { say 'Could not install Plymouth again.' >&2; return 1; }
    repaired=yes
  fi
  fresh=$(mktemp -d) || return 1
  ( theme_files "$fresh" ) || { rm -rf "$fresh"; return 1; }
  for f in "$fresh"/*; do
    cmp -s "$f" "$theme/${f##*/}" || changed=yes
  done
  if [ -n "$changed" ]; then
    mkdir -p "$theme" && cp -p "$fresh"/* "$theme"/ || { rm -rf "$fresh"; return 1; }
  fi
  rm -rf "$fresh"
  if ! theme_chosen; then
    if [ -f "$conf" ]; then choose_theme_in "$conf"; else mkdir -p "${conf%/*}" && printf '[Daemon]\nTheme=ringmeow\n' > "$conf"; fi || return 1
    repaired=yes
  fi
  if [ -f "$state/alternative" ] && uses_alternative &&
     [ "$(update-alternatives --query default.plymouth 2>/dev/null | sed -n 's/^Value: //p')" != "$theme/ringmeow.plymouth" ]; then
    choose_alternative || return 1
    repaired=yes
  fi
  case "$(cat "$state/method" 2>/dev/null)" in
    pi)
      # A system upgrade can move the command line (for example from
      # /boot to /boot/firmware), so use the one this computer has now.
      file=${2:-$(cat "$state/cmdline-file" 2>/dev/null)}
      if [ ! -f "$file" ]; then
        for candidate in /boot/firmware/cmdline.txt /boot/cmdline.txt; do
          if [ -f "$candidate" ]; then file=$candidate; break; fi
        done
      fi
      if [ -n "$file" ] && [ -f "$file" ] && [ "$(wc -l < "$file")" -le 1 ]; then
        line=$(head -n 1 "$file")
        added=
        for word in $words; do
          case " $line " in *" $word "*) ;; *) line="$line $word"; added="$added $word" ;; esac
        done
        if [ -n "$added" ]; then
          if [ "$file" != "$(cat "$state/cmdline-file" 2>/dev/null)" ]; then
            cp -p "$file" "$state/cmdline.txt" && printf '%s\n' "$file" > "$state/cmdline-file" && : > "$state/added-words" || return 1
          fi
          write_cmdline "$file" "$line" || { say "Could not update $file." >&2; return 1; }
          printf '%s\n' "$(cat "$state/added-words") $added" > "$state/added-words"
          repaired=yes
        fi
      fi
      ;;
    grub)
      if [ ! -f "$grub_cfg" ]; then
        write_grub_cfg && update-grub >/dev/null 2>&1 || { say 'Could not update GRUB.' >&2; return 1; }
        repaired=yes
      fi
      ;;
  esac
  [ -n "$repaired$changed" ] || return 0
  rebuild || return 1
  if [ -n "$repaired" ]; then
    say 'The Ringmeow start-up logo was switched back on (a system change had turned part of it off).'
  else
    say 'The Ringmeow start-up logo was updated.'
  fi
}
[ "$(id -u)" -eq 0 ] || { say 'Run this as root.' >&2; exit 1; }
case "${1:-}" in
  on) turn_on "${2:-}" "${3:-}" ;;
  refresh) refresh "${2:-}" "${3:-}" ;;
  off)
    turn_off || exit 1
    if [ "${2:-}" = remember ]; then mkdir -p "$state" && : > "$state/off"; fi
    ;;
  *) say 'Usage: on pi CMDLINE | on grub | refresh [pi CMDLINE | grub] | off remember|forget' >&2; exit 2 ;;
esac
RINGMEOW_BOOT_LOGO_HELPER
}

# Prints "pi CMDLINE" or "grub" where the start-up logo is supported.
boot_logo_method() {
  maintenance_supported || return 1
  command -v systemd-detect-virt >/dev/null 2>&1 || return 1
  case "$(systemd-detect-virt --container 2>/dev/null || :)" in none) ;; *) return 1 ;; esac
  if grep -qiE 'microsoft|wsl' /proc/sys/kernel/osrelease 2>/dev/null; then return 1; fi
  if grep -qs 'Raspberry Pi' /proc/device-tree/model; then
    for file in /boot/firmware/cmdline.txt /boot/cmdline.txt; do
      if [ -f "$file" ]; then printf 'pi %s\n' "$file"; return 0; fi
    done
    return 1
  fi
  if [ -f /etc/default/grub ] && command -v update-grub >/dev/null 2>&1; then
    printf 'grub\n'
    return 0
  fi
  return 1
}

boot_logo_run() {
  boot_logo_helper_text | run_as_root sh -c 'umask 077; helper=$(mktemp) || exit 1; cat > "$helper"; sh "$helper" "$@" < /dev/null; result=$?; rm -f "$helper"; exit $result' sh "$@"
}

boot_logo_status() {
  method=$(boot_logo_method) || { printf 'unsupported\n'; return 0; }
  if run_as_root test -e "$boot_logo_state/restore-failed"; then printf 'turning it off did not finish (try main menu option 12 again)\n'
  elif run_as_root test -e "$boot_logo_state/on"; then printf 'on\n'
  elif run_as_root test -e "$boot_logo_state/off"; then printf 'off (turned off by you)\n'
  else printf 'off\n'
  fi
}

boot_logo_turn_on() {
  # shellcheck disable=SC2086 # $method is "pi FILE" or "grub"
  if boot_logo_run on $method; then
    printf 'The Ringmeow logo will show the next time this computer starts.\n'
    printf 'To turn it off: main menu option 12 (Start-up logo).\n'
  else
    printf 'Ringmeow works as normal without it.\n' >&2
  fi
}

# What the start-up logo is and what it changes, shown before asking.
boot_logo_explain() {
  printf 'The start-up logo shows the Ringmeow logo on a navy screen while this computer\n'
  printf 'starts, instead of lines of scrolling text. To do this it installs Plymouth (the\n'
  printf 'usual Linux start-up screen) and adds "quiet splash" to the start-up settings:\n'
  printf 'on a PC as a small extra GRUB settings file of its own, and on a Raspberry Pi\n'
  printf 'in cmdline.txt, after keeping a copy of it. Ringmeow works the same with or\n'
  printf 'without it. Main menu option 12 turns it off again and puts the start-up screen\n'
  printf 'from before back.\n'
}

# Reads a yes or no answer into $answer: yes, no, or the default $1 for Enter.
# Asks again for anything else. Express setup answers $1 by itself.
ask_yes_no() {
  while :; do
    read_answer answer "$1" || { answer=; return 1; }
    case "$(printf '%s' "$answer" | tr '[:upper:]' '[:lower:]')" in
      '') answer=$1; return 0 ;;
      y|yes) answer=yes; return 0 ;;
      n|no) answer=no; return 0 ;;
    esac
    printf 'Please type y or n: '
  done
}

# During setup: offer the start-up logo, unless it is on already or was turned
# off. Express setup answers Yes by itself; No is remembered, like turning it
# off, so setup does not ask again (main menu option 12 can still add it).
add_boot_logo() {
  method=$(boot_logo_method) || return 0
  if run_as_root test -e "$boot_logo_state/on"; then
    # shellcheck disable=SC2086 # the method is one or two words
    boot_logo_run refresh $method || printf 'Could not check the start-up logo. Ringmeow works as normal; main menu option 12 can turn the logo off and on again.\n' >&2
    return 0
  fi
  if run_as_root test -e "$boot_logo_state/off"; then
    return 0
  fi
  printf '\n'
  boot_logo_explain
  printf 'Show the Ringmeow logo when this computer starts? (recommended) [Y/n] '
  ask_yes_no yes || return 0
  # Only a clear No is remembered, so setup does not ask again.
  if [ "$answer" = no ]; then
    run_as_root mkdir -p "$boot_logo_state" && run_as_root sh -c ': > "$1/off"' sh "$boot_logo_state" ||
      printf 'Could not note your answer, so setup may ask again next time.\n' >&2
    printf 'The start-up logo was not added. Main menu option 12 can add it later.\n'
    return 0
  fi
  printf 'Adding the Ringmeow start-up logo. This can take a minute...\n'
  boot_logo_turn_on
}

boot_logo_menu() {
  printf '\n'
  if ! method=$(boot_logo_method); then
    printf 'The start-up logo works on a Raspberry Pi or a Debian PC that starts with GRUB.\n'
    printf 'This computer has no start-up screen it can change (for example a container or WSL).\n'
    return 0
  fi
  if run_as_root test -e "$boot_logo_state/restore-failed"; then
    printf 'Turning the start-up logo off did not finish last time.\n'
    printf 'Try again to put back the start-up screen from before? [Y/n] '
    ask_yes_no yes || return 0
    if [ "$answer" = yes ] && boot_logo_run off remember; then
      printf 'The start-up logo is off from the next start. Setup will leave it off.\n'
    fi
  elif run_as_root test -e "$boot_logo_state/on"; then
    printf 'The Ringmeow start-up logo is on.\n'
    printf 'Turn it off and put back the start-up screen from before? [y/N] '
    ask_yes_no no || return 0
    if [ "$answer" = yes ] && boot_logo_run off remember; then
      printf 'The start-up logo is off from the next start. Setup will leave it off.\n'
    fi
  else
    boot_logo_explain
    printf 'Show the Ringmeow logo when this computer starts? [Y/n] '
    ask_yes_no yes || return 0
    if [ "$answer" = yes ]; then printf 'This can take a minute...\n'; boot_logo_turn_on; fi
  fi
}

# Nightly check: a small script and timer, added by interactive setup, that
# each night puts back the start-up logo if an update reset it and checks
# that what setup switched on (firewall, Fail2Ban, automatic security updates,
# the Ringmeow service) is still on. It never changes the firewall or any
# other setting by itself; it reports in health diagnostics (main menu 5).
# Uninstall removes all of it.
nightly_lib=/usr/local/lib/ringmeow-setup
nightly_dir=/var/lib/ringmeow-setup
nightly_unit=ringmeow-nightly-check

nightly_check_text() {
  cat <<'RINGMEOW_NIGHTLY'
#!/bin/sh
# Ringmeow nightly check, run as root by ringmeow-nightly-check.timer.
#   check   (default) repair the start-up logo, compare with what setup left
#   record  note what is switched on now, as what setup left
# Written by the Ringmeow setup script; uninstalling Ringmeow removes it.
set -u
umask 022
PATH=/usr/sbin:/usr/bin:/sbin:/bin
export PATH LC_ALL=C
lib=/usr/local/lib/ringmeow-setup
dir=/var/lib/ringmeow-setup
firewall_state() {
  command -v ufw >/dev/null 2>&1 && ufw status 2>/dev/null | head -n 1 | grep -qx 'Status: active' && echo on || echo off
}
fail2ban_state() {
  command -v fail2ban-client >/dev/null 2>&1 && fail2ban-client status ringmeow-dashboard >/dev/null 2>&1 && echo on || echo off
}
updates_state() {
  dpkg-query -W -f='${db:Status-Status}' unattended-upgrades 2>/dev/null | grep -qx installed &&
    apt-config dump 2>/dev/null | grep -Eq '^APT::Periodic::Unattended-Upgrade "([1-9]|always)' &&
    systemctl is-enabled --quiet apt-daily-upgrade.timer 2>/dev/null && echo on || echo off
}
service_state() {
  systemctl is-active --quiet ringmeow.service && echo on || echo off
}
items='firewall fail2ban updates service'
write() {
  mkdir -p "$dir" && cat > "$dir/$1.new" && mv -f "$dir/$1.new" "$dir/$1"
}
case "${1:-check}" in
  record)
    states=
    for item in $items; do states="$states$item=$("${item}_state")
"; done
    if ! printf '%s' "$states" | write expected; then
      echo "Could not save the setup record in $dir." >&2
      exit 1
    fi
    exit 0
    ;;
  check) ;;
  *) echo 'Usage: nightly-check [check|record]' >&2; exit 2 ;;
esac
problems=
problem() { problems="$problems$1
"; }
logo=
if [ -f /var/lib/ringmeow-boot-logo/on ] && [ -f "$lib/boot-logo" ]; then
  if out=$(sh "$lib/boot-logo" refresh 2>&1 < /dev/null); then
    logo=$(printf '%s' "$out" | tail -n 1)
  else
    problem "The start-up logo could not be put back: $(printf '%s' "$out" | tail -n 1)"
  fi
fi
if [ -f /var/lib/ringmeow-boot-logo/restore-failed ]; then
  problem 'Turning the start-up logo off did not finish. To try again: run the setup script, main menu option 12.'
fi
record_ok=yes
for item in $items; do
  [ "$(grep -c "^$item=" "$dir/expected" 2>/dev/null)" = 1 ] && grep -Eqx "$item=(on|off)" "$dir/expected" || record_ok=no
done
if [ "$record_ok" = no ]; then
  problem 'The setup record is missing or incomplete, so not everything can be checked. To make a new one: run the setup script and choose 1 (Install, upgrade or repair).'
fi
for item in $items; do
  [ "$(sed -n "s/^$item=//p" "$dir/expected" 2>/dev/null)" = on ] || continue
  [ "$("${item}_state")" = on ] && continue
  case "$item" in
    firewall) problem 'The firewall (UFW) is off; setup had turned it on. To turn it on again: run the setup script, main menu option 8.' ;;
    fail2ban) problem 'Fail2Ban login protection is not running. To repair: run the setup script and choose 1 (Install, upgrade or repair).' ;;
    updates) problem 'Automatic security updates are off. To turn them on again: run the setup script, main menu option 6.' ;;
    service) problem 'The Ringmeow service is not running. Main menu option 5 (health diagnostics) shows more.' ;;
  esac
done
{
  printf 'checked=%s\n' "$(date -u +%Y-%m-%dT%H:%MZ)"
  if [ -z "$problems" ]; then printf 'result=purrfect\n'; else printf 'result=attention\n'; fi
  [ -z "$logo" ] || printf 'logo=%s\n' "$logo"
  printf '%s' "$problems" | sed '/^$/d; s/^/problem=/'
} | write nightly || { echo "Could not save the result in $dir." >&2; saved=no; }
[ -z "$logo" ] || echo "$logo"
if [ -z "$problems" ]; then
  echo 'Everything is purrrrfect.'
else
  printf '%s' "$problems"
fi
[ "${saved:-yes}" = yes ]
RINGMEOW_NIGHTLY
}

nightly_supported() {
  command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]
}

# Add or update the nightly check, then note what is switched on now.
install_nightly_check() {
  nightly_supported || return 0
  if ! safe_root_dir "$nightly_lib" create || ! safe_root_dir "$nightly_dir" create; then
    printf 'Could not add the nightly check (%s or %s is not a safe folder); Ringmeow works as normal without it.\n' "$nightly_lib" "$nightly_dir" >&2
    return 0
  fi
  { nightly_check_text; printf '%s\n' '#RINGMEOW-SPLIT#'; boot_logo_helper_text; } | run_as_root sh -c '
    set -e
    lib=$1 unit=$2
    mkdir -p "$lib"
    tmp=$(mktemp -d)
    trap "rm -rf \"$tmp\"" EXIT
    awk -v a="$tmp/nightly-check" -v b="$tmp/boot-logo" '"'"'$0 == "#RINGMEOW-SPLIT#" { out = b; next } { print > (out ? out : a) }'"'"'
    chmod 0755 "$tmp/nightly-check"; chmod 0644 "$tmp/boot-logo"
    mv -f "$tmp/nightly-check" "$lib/nightly-check"; mv -f "$tmp/boot-logo" "$lib/boot-logo"
    printf "%s\n" "[Unit]" "Description=Ringmeow nightly check (start-up logo, firewall, Fail2Ban, updates)" "After=network-online.target" "" "[Service]" "Type=oneshot" "ExecStart=/bin/sh $lib/nightly-check" "Nice=10" "IOSchedulingClass=idle" > "/etc/systemd/system/$unit.service"
    printf "%s\n" "[Unit]" "Description=Ringmeow nightly check, after the night-time updates" "" "[Timer]" "OnCalendar=*-*-* 05:15" "RandomizedDelaySec=30min" "Persistent=true" "" "[Install]" "WantedBy=timers.target" > "/etc/systemd/system/$unit.timer"
    chmod 0644 "/etc/systemd/system/$unit.service" "/etc/systemd/system/$unit.timer"
    systemctl daemon-reload
    systemctl enable --now "$unit.timer" >/dev/null 2>&1
    sh "$lib/nightly-check" record
  ' sh "$nightly_lib" "$nightly_unit" || { printf 'Could not add the nightly check; Ringmeow works as normal without it.\n' >&2; return 0; }
  printf '\nEvery night Ringmeow checks that everything is still purrrrfect: main menu option 5 shows the result.\n'
}

# The login message ("Welcome to Ringmeow!"). The package only ships it; the
# setup assistant switches it on. A marker remembers that it did, so a message
# someone deleted stays deleted on upgrade and repair.
login_hook=/etc/update-motd.d/60-ringmeow
login_marker=/var/lib/ringmeow-setup/login-message

# Makes sure a folder setup writes into (or removes from) as root is safe:
# every folder above it, then the folder itself, are real folders owned by
# root that nobody else can write to. With "create", a missing folder is made
# (0755) once the folders above it have passed. Only root can change such
# folders afterwards.
safe_root_dir() {
  run_as_root sh -c '
    ok() {
      [ -d "$1" ] && [ ! -L "$1" ] && [ "$(stat -c %u -- "$1")" = 0 ] || return 1
      case $(stat -c %A -- "$1") in ?????w????|????????w?) return 1 ;; esac
    }
    leaf=$1 d=${1%/*}
    [ -n "$d" ] || d=/
    while :; do
      ok "$d" || exit 1
      [ "$d" = / ] && break
      d=${d%/*}
      [ -n "$d" ] || d=/
    done
    if [ "$2" = create ] && [ ! -e "$leaf" ] && [ ! -L "$leaf" ]; then
      mkdir -m 0755 -- "$leaf" || exit 1
    fi
    ok "$leaf"
  ' sh "$1" "${2:-}"
}

add_login_message() {
  if ! safe_root_dir "${login_hook%/*}" create || ! safe_root_dir "${login_marker%/*}" create; then
    printf 'Could not add the login message (%s or %s is not a safe folder); Ringmeow works as normal without it.\n' "${login_hook%/*}" "${login_marker%/*}" >&2
    return 0
  fi
  run_as_root sh -c '
    set -eu
    umask 022
    hook=$1 marker=$2 src=/usr/lib/ringmeow/60-ringmeow
    hookdir=${hook%/*} markdir=${marker%/*}
    [ -f "$src" ] && [ ! -L "$src" ] || exit 0
    # The note that setup has dealt with the message. It is put in place by
    # renaming, so it never follows a link or lands inside a folder.
    note() {
      if [ -f "$marker" ] && [ ! -L "$marker" ]; then return 0; fi
      t=$(mktemp "$markdir/.login-message.XXXXXX")
      mv -fT "$t" "$marker" || { rm -f "$t"; return 1; }
    }
    # A message already there (from an older package, or edited by its
    # owner) is left exactly as it is. Anything else at that name (a link, a
    # folder) is left alone too.
    if [ -e "$hook" ] || [ -L "$hook" ]; then
      if [ -f "$hook" ] && [ ! -L "$hook" ]; then note; fi
      exit 0
    fi
    # Deleted after setup added it: it stays deleted.
    if [ -e "$marker" ] || [ -L "$marker" ]; then exit 0; fi
    # Deleted under 1.0.17 or earlier, noted by the package before upgrading
    # (in its own data folder if the setup folder could not be used).
    if [ -e /var/lib/ringmeow-login-message-off ] || [ -L /var/lib/ringmeow-login-message-off ]; then
      note
      rm -f /var/lib/ringmeow-login-message-off
      exit 0
    fi
    # Deleted while an older package (1.0.17 or earlier) owned it: dpkg still
    # lists it among the package files, so it stays deleted too.
    if dpkg-query -W -f="\${Conffiles}\n" ringmeow 2>/dev/null |
      awk -v f="$hook" "\$1 == f { found = 1 } END { exit !found }"; then
      note
      exit 0
    fi
    # Published with a hard link, which never replaces anything that
    # appeared meanwhile. If setup stops before the note is made, the next
    # run finds the message and makes the note.
    t=$(mktemp "$hookdir/.60-ringmeow.XXXXXX")
    if cat "$src" > "$t" && chmod 0755 "$t" && ln -T -- "$t" "$hook"; then
      rm -f -- "$t"
    else
      rm -f -- "$t"
      exit 1
    fi
    note
  ' sh "$login_hook" "$login_marker" || printf 'Could not add the login message; Ringmeow works as normal without it.\n' >&2
}

login_message_present() {
  run_as_root sh -c 'for f do [ -e "$f" ] || [ -L "$f" ] && exit 0; done; exit 1' sh "$login_hook" "$login_marker" /var/lib/ringmeow-login-message-off
}

# Removes the login message and setup's note, each only from a folder that
# passes the safety check (a missing folder has nothing to remove). A link
# is removed itself (never what it points to); a folder at the message's
# name is left and reported.
remove_login_message() {
  status=0
  if run_as_root test -e "${login_hook%/*}" || run_as_root test -L "${login_hook%/*}"; then
    if safe_root_dir "${login_hook%/*}"; then
      run_as_root sh -c '
        if [ -L "$1" ] || [ -f "$1" ]; then
          rm -f -- "$1"
        elif [ -e "$1" ]; then
          echo "Left $1 in place: it is not a file." >&2
          exit 1
        fi
      ' sh "$login_hook" || status=1
    else
      printf '%s is not a safe folder, so nothing was removed from it.\n' "${login_hook%/*}" >&2
      status=1
    fi
  fi
  if run_as_root test -e "${login_marker%/*}" || run_as_root test -L "${login_marker%/*}"; then
    if safe_root_dir "${login_marker%/*}"; then
      run_as_root rm -rf -- "$login_marker" || status=1
    else
      printf '%s is not a safe folder, so nothing was removed from it.\n' "${login_marker%/*}" >&2
      status=1
    fi
  fi
  if run_as_root test -e /var/lib/ringmeow-login-message-off || run_as_root test -L /var/lib/ringmeow-login-message-off; then
    if safe_root_dir /var/lib; then
      run_as_root rm -f /var/lib/ringmeow-login-message-off || status=1
    else
      printf '/var/lib is not a safe folder, so nothing was removed from it.\n' >&2
      status=1
    fi
  fi
  return "$status"
}

# After a menu change (updates, firewall, security), note the new state.
nightly_record() {
  run_as_root test -f "$nightly_lib/nightly-check" || return 0
  # Only from, and into, folders that pass the safety check.
  safe_root_dir "$nightly_lib" && safe_root_dir "$nightly_dir" || return 0
  run_as_root sh "$nightly_lib/nightly-check" record || :
}

# Removes the nightly check's timer, then its two folders, each only from a
# parent folder that passes the safety check (the folder itself may be a
# link: only the link is removed then).
remove_nightly_check() {
  status=0
  run_as_root sh -c '
    unit=$1
    # A broken link left in place of either file counts too.
    if [ -e "/etc/systemd/system/$unit.timer" ] || [ -L "/etc/systemd/system/$unit.timer" ] ||
      [ -e "/etc/systemd/system/$unit.service" ] || [ -L "/etc/systemd/system/$unit.service" ]; then
      systemctl disable --now "$unit.timer" >/dev/null 2>&1 || :
      rm -f "/etc/systemd/system/$unit.timer" "/etc/systemd/system/$unit.service" || failed=1
      systemctl daemon-reload 2>/dev/null || :
      [ -z "${failed:-}" ] || { echo "Could not remove the nightly check timer." >&2; exit 1; }
    fi
  ' sh "$nightly_unit" || status=1
  for d in "$nightly_lib" "$nightly_dir"; do
    run_as_root test -e "$d" || run_as_root test -L "$d" || continue
    if safe_root_dir "${d%/*}"; then
      run_as_root rm -rf -- "$d" || status=1
    else
      printf '%s is not a safe folder, so %s was left in place.\n' "${d%/*}" "$d" >&2
      status=1
    fi
  done
  return "$status"
}

nightly_report() {
  if run_as_root test -f "$nightly_dir/nightly"; then
    report=$(run_as_root cat "$nightly_dir/nightly")
    checked=$(printf '%s\n' "$report" | sed -n 's/^checked=//p')
    if printf '%s\n' "$report" | grep -qx 'result=purrfect'; then
      printf 'Nightly check (%s): everything is purrrrfect.\n' "$checked"
    else
      printf 'Nightly check (%s): needs your attention:\n' "$checked"
      printf '%s\n' "$report" | sed -n 's/^problem=/  - /p'
    fi
    printf '%s\n' "$report" | sed -n 's/^logo=/  /p'
  elif run_as_root test -f "/etc/systemd/system/$nightly_unit.timer"; then
    printf 'Nightly check: it runs for the first time tonight.\n'
  fi
}

change_linux_password() {
  printf '\nChange your Linux user password\n'
  printf 'This is the password you use to log in to this computer (on its screen or over SSH).\n'
  printf 'It is not your Ringmeow Dashboard password. Ringmeow does not see or store it.\n'
  default_user=${SUDO_USER:-}
  [ -n "$default_user" ] || default_user=$(id -un 2>/dev/null || :)
  [ "$default_user" = root ] && default_user=
  if [ -n "$default_user" ]; then
    printf 'Account name [%s] (type 0 to cancel): ' "$default_user"
  else
    printf 'Account name (Enter to cancel): '
  fi
  IFS= read -r account || return 0
  account=$(printf '%s' "$account" | LC_ALL=C sed 's/^[[:space:]]*//;s/[[:space:]]*$//')
  [ "$account" = 0 ] && { printf 'No changes have been made.\n'; return 0; }
  account=${account:-$default_user}
  [ -n "$account" ] || { printf 'No changes have been made.\n'; return 0; }
  if ! printf '%s\n' "$account" | LC_ALL=C grep -Eqx '[a-z_][a-z0-9_.-]*[$]?'; then
    printf 'There is no account called %s.\n' "$account"
    return 0
  fi
  entry=$(getent passwd -- "$account" 2>/dev/null || :)
  if [ -z "$entry" ]; then
    printf 'There is no account called %s.\n' "$account"
    return 0
  fi
  uid=$(printf '%s\n' "$entry" | cut -d: -f3)
  shell=$(printf '%s\n' "$entry" | cut -d: -f7)
  case "$shell" in */nologin|*/false|'') printf '%s is a system account without a login. Choose your own account.\n' "$account"; return 0 ;; esac
  if [ "$uid" -lt 1000 ] || [ "$uid" -ge 60000 ]; then
    printf '%s is a system account. Choose your own account, for example the one you log in with.\n' "$account"
    return 0
  fi
  printf 'Type the new password twice when asked. Nothing is shown while you type.\n'
  if run_as_root passwd -- "$account"; then
    printf 'The password for %s has been changed. Use it next time you log in.\n' "$account"
    if [ -n "${SSH_CONNECTION:-}" ] || [ -n "${SSH_TTY:-}" ]; then
      printf 'Your current SSH session stays connected.\n'
    fi
  else
    printf 'The password was not changed.\n' >&2
  fi
}

backup_file() {
  default_file="ringmeow-$(date +%Y%m%d-%H%M%S).ringmeow-backup"
  printf 'Backup file [%s]: ' "$default_file" >&2
  IFS= read -r file || return 1
  printf '%s\n' "${file:-$default_file}"
}

# Optional virus protection (menu option 11). It installs the standard Debian
# ClamAV packages and a small helper; Ringmeow itself never depends on it.
antivirus_helper=/usr/local/sbin/ringmeow-antivirus

antivirus_helper_text() {
  cat <<'RINGMEOW_ANTIVIRUS_HELPER'
#!/bin/sh
# Ringmeow virus protection: an optional helper around the standard Debian
# ClamAV packages, written by the Ringmeow setup script (menu option 11).
# It is separate from Ringmeow itself. "ringmeow-antivirus remove" takes it
# all away again. The usual ClamAV commands (clamscan, freshclam) work too.
set -u
umask 077
PATH=/usr/sbin:/usr/bin:/sbin:/bin
export PATH
state=/var/lib/ringmeow-antivirus
logs=/var/log/ringmeow-antivirus
quarantine=$state/quarantine
index=$state/quarantine.index
conf_dir=/etc/ringmeow-antivirus
# Ringmeow's own scanner settings. The standard clamd.conf is left as it is;
# the scanner's AppArmor profile is told it may read this file (see below).
clamd_conf=/etc/clamav/ringmeow-clamd.conf
apparmor_profile=/etc/apparmor.d/usr.sbin.clamd
apparmor_local=/etc/apparmor.d/local/usr.sbin.clamd
apparmor_mark='# Ringmeow virus protection: lets the scanner read its settings (removed with ringmeow-antivirus remove)'
units=/etc/systemd/system
dropin_dir=$units/clamav-daemon.service.d
dropin=$dropin_dir/ringmeow-antivirus.conf
socket=/run/clamav/clamd.ctl
excludes='/proc /sys /dev /run /var/lib/clamav /var/lib/ringmeow-antivirus /var/log/ringmeow-antivirus /mnt /media'

say() { printf '%s\n' "$*"; }
fail() { printf '%s\n' "$*" >&2; exit 1; }
[ "$(id -u)" -eq 0 ] || fail 'Run this as root, for example: sudo ringmeow-antivirus status'

installed() { [ -e "$state/enabled" ]; }
need_installed() { installed || fail 'Virus protection is not turned on. Turn it on from the Ringmeow setup menu (option 11).'; }
mem_kb() { awk -v k="$1:" '$1 == k {print $2}' /proc/meminfo; }
installed_packages() { dpkg-query -W -f='${db:Status-Status} ${Package}\n' 2>/dev/null | awk '$1 == "installed" {print $2}' | sort -u; }

apt_install() {
  before=$(mktemp) && after=$(mktemp) || return 1
  installed_packages > "$before"
  if ! DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=600 install -y --no-install-recommends -- "$@"; then
    DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=600 update &&
      DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=600 install -y --no-install-recommends -- "$@" || { rm -f "$before" "$after"; return 1; }
  fi
  installed_packages > "$after"
  # Remember only what this helper added, so "remove" never takes away
  # anything that was installed before.
  comm -13 "$before" "$after" >> "$state/packages"
  sort -u -o "$state/packages" "$state/packages"
  rm -f "$before" "$after"
}

write_unit() { cat > "$1"; chmod 0644 "$1"; }

# Refresh the scanner's AppArmor rules only if they are in use right now,
# so a profile someone has turned off stays off.
apparmor_reload() {
  [ -f "$apparmor_profile" ] && command -v apparmor_parser >/dev/null 2>&1 || return 0
  grep -q '^/usr/sbin/clamd ' /sys/kernel/security/apparmor/profiles 2>/dev/null || return 0
  apparmor_parser -r "$apparmor_profile" >/dev/null 2>&1
}

# The packaged AppArmor profile lets the scanner read only
# /etc/clamav/clamd.conf. Its local file is the supported place to add to it.
apparmor_allow() {
  [ -f "$apparmor_profile" ] || return 0
  mkdir -p "${apparmor_local%/*}"
  if ! grep -qxF "$clamd_conf r," "$apparmor_local" 2>/dev/null; then
    printf '%s\n%s r,\n' "$apparmor_mark" "$clamd_conf" >> "$apparmor_local"
    chmod 0644 "$apparmor_local"
  fi
  apparmor_reload
}

# Take back only Ringmeow's two lines. The file itself stays, even if empty,
# because the profile includes it.
apparmor_unallow() {
  [ -f "$apparmor_local" ] || return 0
  grep -qxF "$clamd_conf r," "$apparmor_local" || return 0
  kept=$(mktemp) || return 0
  grep -vxF -e "$apparmor_mark" -e "$clamd_conf r," "$apparmor_local" > "$kept"
  cat "$kept" > "$apparmor_local"
  rm -f "$kept"
  apparmor_reload || :
}

write_files() {
  write_unit "$units/ringmeow-antivirus-scan@.service" <<'UNIT'
[Unit]
Description=Ringmeow virus protection: %i scan (ClamAV)
After=clamav-freshclam.service

[Service]
Type=oneshot
ExecStart=/usr/local/sbin/ringmeow-antivirus run-scan %i
# Calls come first: scans only use spare processor and disk time.
Nice=19
CPUSchedulingPolicy=idle
IOSchedulingClass=idle
UNIT
  write_unit "$units/ringmeow-antivirus-scan.timer" <<'UNIT'
[Unit]
Description=Ringmeow virus protection: weekly full scan

[Timer]
OnCalendar=Sun *-*-* 00:30:00
RandomizedDelaySec=30min
Persistent=true
Unit=ringmeow-antivirus-scan@scheduled.service

[Install]
WantedBy=timers.target
UNIT
  write_unit /etc/logrotate.d/ringmeow-antivirus <<'ROTATE'
/var/log/ringmeow-antivirus/realtime.log {
  weekly
  rotate 8
  compress
  missingok
  notifempty
  copytruncate
}
ROTATE
  systemctl daemon-reload
}

write_realtime_files() {
  mkdir -p "$dropin_dir"
  {
    say '# Ringmeow virus protection: ClamAV scanner settings for real-time protection.'
    say '# Written by ringmeow-antivirus; the standard /etc/clamav/clamd.conf is left as it is.'
    say 'LocalSocket /run/clamav/clamd.ctl'
    say 'FixStaleSocket true'
    say 'LocalSocketGroup clamav'
    say 'LocalSocketMode 660'
    say 'User clamav'
    say 'DatabaseDirectory /var/lib/clamav'
    say 'LogFile /var/log/clamav/clamd.log'
    say 'LogTime true'
    say 'Foreground true'
    say 'MaxThreads 4'
    for dir in $excludes; do say "ExcludePath ^$dir"; done
    # Not /tmp: the scanner itself works there, and ClamAV refuses to watch it.
    for dir in /home /root /var/tmp /srv; do [ -d "$dir" ] && say "OnAccessIncludePath $dir"; done
    say 'OnAccessExcludeUname clamav'
    say 'OnAccessPrevention no'
    say 'OnAccessMaxFileSize 25M'
  } > "$clamd_conf"
  chmod 0644 "$clamd_conf"
  write_unit "$dropin" <<'UNIT'
# Ringmeow virus protection: use its scanner settings (removed with ringmeow-antivirus remove).
[Service]
ExecStart=
ExecStart=/usr/sbin/clamd --foreground=true --config-file=/etc/clamav/ringmeow-clamd.conf
Nice=10
UNIT
  write_unit "$units/ringmeow-antivirus-realtime.service" <<'UNIT'
[Unit]
Description=Ringmeow virus protection: real-time scanning (ClamAV)
Requires=clamav-daemon.socket
After=clamav-daemon.socket clamav-daemon.service

[Service]
ExecStart=/usr/sbin/clamonacc --foreground --fdpass --wait --config-file=/etc/clamav/ringmeow-clamd.conf --log=/var/log/ringmeow-antivirus/realtime.log
Restart=on-failure
RestartSec=30
Nice=10

[Install]
WantedBy=multi-user.target
UNIT
  systemctl daemon-reload
}

cmd_setup() {
  command -v apt-get >/dev/null 2>&1 && [ -d /run/systemd/system ] || fail 'Virus protection needs a Debian-based system running systemd.'
  free_kb=$(df -Pk /var | awk 'NR == 2 {print $4}')
  [ "${free_kb:-0}" -ge 1048576 ] || fail 'Virus protection needs at least 1 GB of free disk space under /var. Nothing was changed.'
  mkdir -p "$state" "$logs" "$quarantine" "$conf_dir"
  chmod 0700 "$state" "$logs" "$quarantine"
  chmod 0755 "$conf_dir"
  touch "$state/packages"
  say 'Installing ClamAV, the standard open-source virus scanner...'
  if ! apt_install clamav clamav-freshclam; then
    installed || rm -rf "$state" "$logs"
    fail 'ClamAV could not be installed. Check the internet connection and try again.'
  fi
  write_files
  say 'Downloading the latest virus definitions. The first download is about 200 MB and can take a few minutes...'
  systemctl stop clamav-freshclam.service >/dev/null 2>&1 || :
  if ! freshclam --stdout >"$logs/first-update.log" 2>&1; then
    ls /var/lib/clamav/*.c[lv]d >/dev/null 2>&1 || say 'The virus definitions could not be downloaded yet. They are retried automatically; scans start working once they arrive.'
  fi
  systemctl enable --now clamav-freshclam.service >/dev/null 2>&1 || say 'Could not start the automatic definition updates (clamav-freshclam).'
  [ -e "$state/enabled" ] || date '+%d %b %Y' > "$state/enabled"
  if [ "${1:-}" != --no-schedule ]; then cmd_schedule on; fi
  say 'Virus protection is on. Virus definitions update automatically every day.'
}

cmd_schedule() {
  need_installed
  case "${1:-}" in
    on) systemctl enable --now ringmeow-antivirus-scan.timer >/dev/null 2>&1 && say 'Automatic scans are on: a full scan every Sunday night (shortly after 00:30), at low priority so calls are not affected.' ;;
    off) systemctl disable --now ringmeow-antivirus-scan.timer >/dev/null 2>&1; say 'Automatic scans are off.' ;;
    *) fail 'Use: ringmeow-antivirus schedule on|off' ;;
  esac
}

cmd_realtime() {
  need_installed
  case "${1:-}" in
    on)
      total=$(mem_kb MemTotal)
      if [ "${total:-0}" -lt 3500000 ]; then
        fail "Real-time protection needs at least 4 GB of memory, because ClamAV keeps all its virus definitions loaded (about 1.5 GB). This computer has about $(( ${total:-0} / 1024 )) MB, so it could slow down calls. Use the automatic weekly scan instead."
      fi
      say 'Installing the ClamAV scanner service...'
      apt_install clamav-daemon clamdscan || fail 'The ClamAV scanner service could not be installed.'
      write_realtime_files
      apparmor_allow || fail 'The AppArmor rules for the ClamAV scanner could not be updated. See: sudo journalctl -k | grep -i apparmor'
      systemctl disable --now clamav-clamonacc.service >/dev/null 2>&1 || :
      systemctl enable clamav-daemon.socket clamav-daemon.service >/dev/null 2>&1 || :
      systemctl restart clamav-daemon.service || fail 'The ClamAV scanner service did not start. See: sudo journalctl -u clamav-daemon'
      systemctl enable --now ringmeow-antivirus-realtime.service >/dev/null 2>&1 || fail 'Real-time scanning did not start. See: sudo journalctl -u ringmeow-antivirus-realtime'
      say 'Real-time protection is on. Files are checked as they are opened or saved in /home, /root, /var/tmp and /srv.'
      say 'It reports threats but never blocks or deletes files. Detections appear in the report.'
      ;;
    off)
      systemctl disable --now ringmeow-antivirus-realtime.service >/dev/null 2>&1 || :
      systemctl disable --now clamav-daemon.service clamav-daemon.socket >/dev/null 2>&1 || :
      say 'Real-time protection is off.'
      ;;
    *) fail 'Use: ringmeow-antivirus realtime on|off' ;;
  esac
}

definitions_version() {
  clamscan --version 2>/dev/null | awk -F / 'NF >= 3 {print "version " $2 ", published " $3; found = 1} END {if (!found) print "none yet"}'
}

cmd_update() {
  need_installed
  say "Virus definitions now: $(definitions_version)"
  say 'Downloading the latest virus definitions...'
  systemctl stop clamav-freshclam.service >/dev/null 2>&1 || :
  if freshclam --stdout >"$logs/manual-update.log" 2>&1; then
    if grep -q 'is up-to-date' "$logs/manual-update.log" && ! grep -q 'updated (version' "$logs/manual-update.log"; then
      say 'Already up to date: there is nothing newer yet.'
    else
      say 'Download complete.'
    fi
  else
    say 'The download did not complete (see the report). It is retried automatically.'
    tail -n 3 "$logs/manual-update.log" | sed 's/^/  /'
  fi
  systemctl start clamav-freshclam.service >/dev/null 2>&1 || :
  if systemctl is-active --quiet clamav-daemon.service; then systemctl reload clamav-daemon.service >/dev/null 2>&1 || :; fi
  say "Virus definitions now: $(definitions_version)"
}

record() { # kind result found log started note
  {
    say "kind=$1"; say "result=$2"; say "found=$3"; say "log=$4"; say "started=$5"; say "finished=$(date '+%d %b %Y %H:%M')"; say "note=$6"
  } > "$state/last-scan"
  printf '%s\t%s\t%s\t%s\t%s\n' "$5" "$1" "$2" "$3" "$4" >> "$state/history"
  tail -n 100 "$state/history" > "$state/history.new" && mv "$state/history.new" "$state/history"
  # Keep the newest 30 scan logs.
  ls -1t "$logs"/scan-*.log 2>/dev/null | tail -n +31 | while IFS= read -r old; do rm -f -- "$old"; done
}

cmd_run_scan() {
  installed || exit 0
  case "${1:-}" in quick|full|scheduled) kind=$1 ;; *) fail 'Unknown scan type.' ;; esac
  mkdir -p "$logs"
  started=$(date '+%d %b %Y %H:%M')
  log=$logs/scan-$(date +%Y%m%d-%H%M%S)-$kind.log
  if [ "$kind" = quick ]; then
    # Where downloaded and copied files usually land. Programs are checked by
    # the full scan. An administrator can list other folders, one per line,
    # in /etc/ringmeow-antivirus/quick-scan-paths.
    paths='/home /root /tmp /var/tmp /srv /var/www'
    if [ -s "$conf_dir/quick-scan-paths" ]; then paths=$(grep '^/' "$conf_dir/quick-scan-paths"); fi
    set --
    for dir in $paths; do [ -d "$dir" ] && set -- "$@" "$dir"; done
    [ "$#" -gt 0 ] || set -- /tmp
  else
    set -- /
  fi
  if ! ls /var/lib/clamav/*.c[lv]d >/dev/null 2>&1; then
    record "$kind" skipped 0 "" "$started" 'no virus definitions yet (they download automatically)'
    exit 0
  fi
  if systemctl is-active --quiet clamav-daemon.service && [ -S "$socket" ] && command -v clamdscan >/dev/null 2>&1; then
    clamdscan --config-file="$clamd_conf" --multiscan --fdpass --infected --log="$log" "$@" >/dev/null 2>&1
  else
    avail=$(mem_kb MemAvailable)
    if [ "${avail:-0}" -lt 1300000 ]; then
      record "$kind" skipped 0 "" "$started" "not enough free memory (a scan needs about 1.3 GB, $(( ${avail:-0} / 1024 )) MB free)"
      exit 0
    fi
    set -- --recursive --infected --log="$log" "$@"
    for dir in $excludes; do set -- --exclude-dir="^$dir" "$@"; done
    clamscan "$@" >/dev/null 2>&1
  fi
  found=$(grep -c ' FOUND$' "$log" 2>/dev/null || :)
  found=${found:-0}
  if [ "$found" -gt 0 ]; then result=found
  elif grep -q 'SCAN SUMMARY' "$log" 2>/dev/null; then result=clean
  else result=error
  fi
  record "$kind" "$result" "$found" "$log" "$started" ''
  exit 0
}

value() { sed -n "s/^$1=//p" "$state/last-scan" 2>/dev/null; }

describe_last_scan() {
  [ -s "$state/last-scan" ] || { say 'Last scan: none yet'; return; }
  kind=$(value kind); [ "$kind" = scheduled ] && kind='automatic full'
  case "$(value result)" in
    clean) say "Last scan: $kind scan on $(value started), no threats found" ;;
    found) say "Last scan: $kind scan on $(value started), $(value found) threat(s) FOUND. See the report." ;;
    skipped) say "Last scan: $kind scan on $(value started) was skipped: $(value note)" ;;
    *) say "Last scan: $kind scan on $(value started) did not finish. See the report." ;;
  esac
}

cmd_scan() {
  need_installed
  case "${1:-}" in quick|full) ;; *) fail 'Use: ringmeow-antivirus scan quick|full' ;; esac
  unit="ringmeow-antivirus-scan@$1.service"
  if systemctl is-active --quiet "$unit"; then say 'That scan is already running.'; return; fi
  # Waiting on the job (not polling the unit) cannot miss a scan that is
  # just starting. Closing the window stops only the waiting, not the scan.
  systemctl start "$unit" &
  waiter=$!
  if [ "$1" = quick ]; then
    say 'Quick scan started: home folders, temporary folders and other places downloaded or copied files usually arrive.'
  else
    say 'Full system scan started. On a Raspberry Pi this can take 30 minutes or more. It runs at low priority, so calls are not affected.'
  fi
  say 'The scan keeps running if you close this window; its result appears in the report.'
  start=$(date +%s)
  while kill -0 "$waiter" 2>/dev/null; do
    sleep 5
    elapsed=$(( $(date +%s) - start ))
    if kill -0 "$waiter" 2>/dev/null && [ $(( elapsed % 60 )) -lt 5 ] && [ "$elapsed" -ge 60 ]; then
      printf '  Still scanning (%s min)...\n' "$(( elapsed / 60 ))"
    fi
  done
  wait "$waiter" 2>/dev/null || :
  describe_last_scan
  if [ "$(value result)" = found ]; then grep ' FOUND$' "$(value log)" | sed 's/^/  /'; fi
}

cmd_status() {
  if ! installed; then say 'Virus protection: off'; return; fi
  say "Virus protection: on (since $(cat "$state/enabled"))"
  version=$(clamscan --version 2>/dev/null)
  say "Scanner: ClamAV $(printf '%s' "$version" | sed 's/^ClamAV //; s|/.*||')"
  case "$version" in
    */*/*) say "Virus definitions: version $(printf '%s' "$version" | cut -d/ -f2), published $(printf '%s' "$version" | cut -d/ -f3-)" ;;
    *) say 'Virus definitions: not downloaded yet' ;;
  esac
  if systemctl is-active --quiet clamav-freshclam.service; then say 'Definition updates: automatic (checked several times a day)'
  else say 'Definition updates: NOT running. Choose "Download the latest virus definitions now", or check: sudo systemctl status clamav-freshclam'
  fi
  if systemctl is-enabled --quiet ringmeow-antivirus-scan.timer 2>/dev/null; then
    next=$(systemctl list-timers --all --no-legend ringmeow-antivirus-scan.timer 2>/dev/null | awk '{print $1, $2, $3}')
    say "Automatic weekly scan: on${next:+ (next: $next)}"
  else
    say 'Automatic weekly scan: off'
  fi
  if systemctl is-active --quiet ringmeow-antivirus-realtime.service; then say 'Real-time protection: on'
  elif systemctl is-enabled --quiet ringmeow-antivirus-realtime.service 2>/dev/null; then say 'Real-time protection: on, but NOT working. See: sudo journalctl -u ringmeow-antivirus-realtime'
  else say 'Real-time protection: off'
  fi
  describe_last_scan
  count=0; [ -s "$index" ] && count=$(wc -l < "$index")
  say "Quarantine: $count file(s)"
}

cmd_report() {
  need_installed
  say 'Virus protection report'
  say '======================='
  cmd_status
  say ''
  say 'Recent scans:'
  if [ -s "$state/history" ]; then
    tail -n 10 "$state/history" | awk -F '\t' '{k=$2; if (k=="scheduled") k="automatic"; r=$3; if (r=="found") r=$4 " threat(s) FOUND"; else if (r=="clean") r="clean"; printf "  %s  %-9s  %s\n", $1, k, r}'
  else
    say '  none yet'
  fi
  say ''
  say 'Threats found by scans (newest first):'
  found=no
  for log in $(ls -1t "$logs"/scan-*.log 2>/dev/null | head -n 10); do
    if grep -q ' FOUND$' "$log"; then
      found=yes
      say "  In $(basename "$log"):"
      grep ' FOUND$' "$log" | sed 's/^/    /'
    fi
  done
  [ "$found" = yes ] || say '  none'
  if [ -e "$units/ringmeow-antivirus-realtime.service" ] || [ -s "$logs/realtime.log" ]; then
    say ''
    say 'Threats found by real-time protection (latest 20):'
    detections=$(grep ' FOUND' "$logs/realtime.log" 2>/dev/null | tail -n 20)
    if [ -n "$detections" ]; then printf '%s\n' "$detections" | sed 's/^/  /'; else say '  none'; fi
  fi
  if [ -s "$index" ]; then
    say ''
    say 'In quarantine:'
    awk -F '\t' '{printf "  %s) %s  %s  (%s)\n", $1, $2, $4, $3}' "$index"
  fi
  say ''
  say 'Latest definition updates:'
  tail -n 4 /var/log/clamav/freshclam.log 2>/dev/null | sed 's/^/  /' || say '  no log yet'
  say ''
  say "Full scan logs are kept in $logs"
}

cmd_lastlog() {
  need_installed
  log=$(value log)
  [ -n "$log" ] && [ -f "$log" ] || fail 'There is no scan log yet.'
  say "$log"; tail -n 200 "$log"
}

system_path() {
  case "$1" in
    /usr/*|/bin/*|/sbin/*|/lib/*|/lib32/*|/lib64/*|/libx32/*|/etc/*|/boot/*|/var/lib/dpkg/*|/var/lib/ringmeow/*|/opt/*) return 0 ;;
  esac
  return 1
}

cmd_quarantine() {
  need_installed
  mkdir -p "$quarantine"; chmod 0700 "$quarantine"; touch "$index"
  case "${1:-list}" in
    list)
      if [ -s "$index" ]; then awk -F '\t' '{printf "  %s) %s  %s  (%s)\n", $1, $2, $4, $3}' "$index"; else say 'The quarantine is empty.'; fi
      ;;
    add)
      log=$(value log)
      [ -n "$log" ] && [ -f "$log" ] && grep -q ' FOUND$' "$log" || { say 'The last scan found nothing to quarantine.'; return; }
      grep ' FOUND$' "$log" | while IFS= read -r line; do
        path=$(printf '%s' "$line" | sed 's/: [^ ]* FOUND$//')
        signature=$(printf '%s' "$line" | sed 's/^.*: \([^ ]*\) FOUND$/\1/')
        if [ ! -f "$path" ] || [ -L "$path" ]; then say "  Already gone: $path"; continue; fi
        if system_path "$path"; then
          say "  Left in place (system or program file; moving it could stop the computer working): $path"
          continue
        fi
        id=$(( $(awk -F '\t' 'BEGIN {m = 0} $1 > m {m = $1} END {print m}' "$index") + 1 ))
        if mv -- "$path" "$quarantine/$id"; then
          chmod 0400 "$quarantine/$id"
          printf '%s\t%s\t%s\t%s\n' "$id" "$(date '+%d %b %Y')" "$signature" "$path" >> "$index"
          say "  Quarantined: $path"
        else
          say "  Could not move: $path"
        fi
      done
      ;;
    restore)
      id=${2:-}
      case "$id" in ''|*[!0-9]*) fail 'Use: ringmeow-antivirus quarantine restore NUMBER' ;; esac
      line=$(awk -F '\t' -v id="$id" '$1 == id' "$index")
      [ -n "$line" ] || fail "There is no file number $id in the quarantine."
      path=$(printf '%s' "$line" | cut -f4-)
      [ ! -e "$path" ] || fail "Not restored: a file already exists at $path"
      [ -d "$(dirname -- "$path")" ] || fail "Not restored: the folder $(dirname -- "$path") no longer exists."
      mv -- "$quarantine/$id" "$path" && chmod 0600 "$path" || fail 'The file could not be restored.'
      awk -F '\t' -v id="$id" '$1 != id' "$index" > "$index.new" && mv "$index.new" "$index"
      say "Restored $path (readable by its owner only; check it before using it)."
      ;;
    empty)
      find "$quarantine" -mindepth 1 -delete
      : > "$index"
      say 'The quarantine is now empty. Those files are permanently deleted.'
      ;;
    *) fail 'Use: ringmeow-antivirus quarantine list|add|restore NUMBER|empty' ;;
  esac
}

cmd_remove() {
  say 'Removing virus protection...'
  systemctl disable --now ringmeow-antivirus-scan.timer ringmeow-antivirus-realtime.service >/dev/null 2>&1 || :
  for unit in ringmeow-antivirus-scan@quick.service ringmeow-antivirus-scan@full.service ringmeow-antivirus-scan@scheduled.service; do
    systemctl stop "$unit" >/dev/null 2>&1 || :
  done
  rm -f "$units/ringmeow-antivirus-scan@.service" "$units/ringmeow-antivirus-scan.timer" "$units/ringmeow-antivirus-realtime.service" "$dropin"
  rmdir "$dropin_dir" 2>/dev/null || :
  systemctl daemon-reload
  apparmor_unallow
  purged=no
  if [ -s "$state/packages" ]; then
    packages=$(while IFS= read -r name; do
      [ "$(dpkg-query -W -f='${db:Status-Status}' "$name" 2>/dev/null)" = installed ] && printf '%s ' "$name"
    done < "$state/packages")
    if [ -n "$packages" ]; then
      # shellcheck disable=SC2086 # package names, one word each
      extra=$(apt-get -s purge $packages 2>/dev/null | awk '/^(Purg|Remv) / {sub(/:.*/, "", $2); print $2}' | while IFS= read -r name; do
        grep -qxF "$name" "$state/packages" || printf '%s ' "$name"
      done)
      if [ -n "$extra" ]; then
        say "ClamAV was left installed, because these other programs need it: $extra"
      else
        # shellcheck disable=SC2086
        DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=600 purge -y -- $packages && purged=yes
      fi
    fi
  fi
  if [ "$purged" = yes ] && grep -qx clamav-base "$state/packages"; then
    rm -rf /var/lib/clamav /var/log/clamav /etc/clamav
  fi
  rm -rf "$state" "$logs" "$conf_dir"
  rm -f "$clamd_conf" /etc/logrotate.d/ringmeow-antivirus /usr/local/sbin/ringmeow-antivirus
  say 'Virus protection has been removed completely. Ringmeow itself was not changed.'
}

case "${1:-}" in
  setup) shift; cmd_setup "$@" ;;
  status) cmd_status ;;
  report) cmd_report ;;
  last-log) cmd_lastlog ;;
  scan) shift; cmd_scan "$@" ;;
  run-scan) shift; cmd_run_scan "$@" ;;
  schedule) shift; cmd_schedule "$@" ;;
  realtime) shift; cmd_realtime "$@" ;;
  update) cmd_update ;;
  quarantine) shift; cmd_quarantine "$@" ;;
  remove) cmd_remove ;;
  *) fail 'Use: ringmeow-antivirus status|report|last-log|scan quick|full|schedule on|off|realtime on|off|update|quarantine ...|remove' ;;
esac
RINGMEOW_ANTIVIRUS_HELPER
}

antivirus_installed() {
  run_as_root test -e /var/lib/ringmeow-antivirus/enabled
}

antivirus_install_helper() {
  helper_file=$(mktemp) || return 1
  antivirus_helper_text > "$helper_file"
  run_as_root install -D -m 0755 "$helper_file" "$antivirus_helper"
  status=$?
  rm -f "$helper_file"
  return "$status"
}

antivirus() {
  # The helper on disk is refreshed from this script, so it stays current.
  if [ "${1:-}" = setup ] || antivirus_installed; then
    antivirus_install_helper || { printf 'Could not write %s.\n' "$antivirus_helper" >&2; return 1; }
  else
    printf 'Virus protection is not turned on.\n'
    return 1
  fi
  run_as_root "$antivirus_helper" "$@"
}

security_check() {
  printf '\nSecurity check\n\n'
  if run_as_root systemctl is-active --quiet ringmeow.service 2>/dev/null; then
    printf '  OK     Ringmeow is running.\n'
  else
    printf '  CHECK  Ringmeow is not running. See main menu option 5 (Run health diagnostics).\n'
  fi
  if command -v ufw >/dev/null 2>&1 || [ -x /usr/sbin/ufw ]; then
    case "$(run_as_root env LC_ALL=C ufw status 2>/dev/null || true)" in
      'Status: active'*) printf '  OK     The firewall (UFW) is on.\n' ;;
      *) printf '  CHECK  The firewall (UFW) is installed but off. See main menu option 8 (Check firewall).\n' ;;
    esac
  else
    printf '  CHECK  No firewall (UFW) is installed. Main menu option 1 (Install, upgrade or repair) offers it.\n'
  fi
  if run_as_root fail2ban-client status ringmeow-dashboard >/dev/null 2>&1; then
    printf '  OK     Login protection (Fail2Ban) is on for the Dashboard.\n'
  else
    printf '  CHECK  Login protection (Fail2Ban) is off. See main menu option 8 (Check firewall).\n'
  fi
  unattended=$(apt-config dump 2>/dev/null | sed -n 's/^APT::Periodic::Unattended-Upgrade "\(.*\)";$/\1/p' | tail -n 1)
  if [ "$unattended" = 1 ] && [ "$(dpkg-query -W -f='${db:Status-Status}' unattended-upgrades 2>/dev/null)" = installed ]; then
    printf '  OK     Automatic security updates are on.\n'
  else
    printf '  CHECK  Automatic security updates are off. See main menu option 6 (Configure operating system updates).\n'
  fi
  waiting=$(apt-get -s -o Debug::NoLocking=1 upgrade 2>/dev/null | grep -c '^Inst ' || true)
  if [ "${waiting:-0}" -gt 0 ]; then
    printf '  CHECK  %s system update(s) are waiting to be installed.\n' "$waiting"
  else
    printf '  OK     No system updates are waiting (as of the last package list check).\n'
  fi
  if [ -e /var/run/reboot-required ]; then
    printf '  CHECK  A restart is needed to finish installing updates.\n'
  fi
  if command -v sshd >/dev/null 2>&1 || [ -x /usr/sbin/sshd ]; then
    sshd_settings=$(run_as_root /usr/sbin/sshd -T 2>/dev/null || true)
    case "$sshd_settings" in
      *'passwordauthentication yes'*) printf '  TIP    SSH accepts passwords. SSH keys with password login turned off are safer.\n' ;;
      *'passwordauthentication no'*) printf '  OK     SSH only accepts keys, not passwords.\n' ;;
    esac
    case "$sshd_settings" in
      *'permitrootlogin yes'*) printf '  CHECK  SSH lets root log in with a password. Consider PermitRootLogin no.\n' ;;
    esac
  fi
  if antivirus_installed; then
    printf '  OK     Virus protection is on. Its report shows what it has found.\n'
  else
    printf '  INFO   Virus protection is off. It is optional: main menu option 11 turns it on.\n'
  fi
  printf '\nNothing was changed.\n'
}

antivirus_try() {
  # A failed step is reported by the helper; it never ends the setup menu.
  antivirus "$@" || :
}

antivirus_confirm() {
  printf '%s [y/N] ' "$1"
  IFS= read -r answer || return 1
  case "$answer" in y|Y|yes|YES) return 0 ;; *) return 1 ;; esac
}

antivirus_menu() {
  while :; do
    printf '\nSecurity and virus protection\n\n'
    if antivirus_installed; then
      antivirus status 2>/dev/null | sed 's/^/  /'
    else
      printf '  Virus protection: off (optional; uses ClamAV, the standard open-source scanner)\n'
    fi
    printf '\n  1) Security check\n  2) Turn on virus protection\n  3) Quick scan\n  4) Full system scan\n  5) Automatic weekly scan on or off\n  6) Real-time protection on or off\n  7) Download the latest virus definitions now\n  8) Report: what virus protection has found\n  9) Quarantine\n 10) Remove virus protection completely\n  0) Back\n\n'
    printf 'Choose an option: '
    IFS= read -r av_choice || return 0
    av_choice=$(printf '%s' "$av_choice" | LC_ALL=C sed 's/^[[:space:]]*//;s/[[:space:]]*$//')
    case "$av_choice" in
      1) security_check ;;
      2)
        if antivirus_installed; then
          printf '\nVirus protection is already on.\n'
          antivirus_confirm 'Repair it (reinstall ClamAV and refresh its settings)?' && antivirus_try setup || :
        else
          printf '\nVirus protection installs ClamAV, the standard open-source virus scanner for Linux.\n'
          printf 'It needs about 500 MB of disk space and downloads about 200 MB of virus definitions,\n'
          printf 'which then update automatically every day. A full scan runs every Sunday night at\n'
          printf 'low priority, so calls are not affected. Nothing in Ringmeow itself changes, and\n'
          printf 'option 10 removes it all again.\n\n'
          antivirus_confirm 'Turn on virus protection?' && antivirus_try setup || :
          if antivirus_installed && [ "$(awk '$1 == "MemTotal:" {print $2}' /proc/meminfo)" -ge 3500000 ]; then
            printf '\nThis computer has enough memory for real-time protection, which checks files\n'
            printf 'as they are saved. It keeps about 1.5 GB of memory in use all the time.\n'
            antivirus_confirm 'Turn on real-time protection too?' && antivirus_try realtime on || :
          fi
        fi
        ;;
      3) antivirus_try scan quick ;;
      4) antivirus_try scan full ;;
      5)
        if antivirus_installed; then
          if run_as_root systemctl is-enabled --quiet ringmeow-antivirus-scan.timer 2>/dev/null; then
            antivirus_confirm 'Automatic weekly scans are on. Turn them off?' && antivirus_try schedule off || :
          else
            antivirus_confirm 'Turn on a full scan every Sunday night?' && antivirus_try schedule on || :
          fi
        else
          printf 'Virus protection is not turned on.\n'
        fi
        ;;
      6)
        if antivirus_installed; then
          if run_as_root systemctl is-enabled --quiet ringmeow-antivirus-realtime.service 2>/dev/null; then
            antivirus_confirm 'Real-time protection is on. Turn it off (frees about 1.5 GB of memory)?' && antivirus_try realtime off || :
          else
            printf '\nReal-time protection checks files as they are opened or saved in home and\n'
            printf 'temporary folders. It reports threats but never blocks or deletes files.\n'
            printf 'It keeps about 1.5 GB of memory in use, so it needs 4 GB or more.\n'
            antivirus_confirm 'Turn on real-time protection?' && antivirus_try realtime on || :
          fi
        else
          printf 'Virus protection is not turned on.\n'
        fi
        ;;
      7) antivirus_try update ;;
      8)
        if antivirus_installed; then
          antivirus_try report
          antivirus_confirm 'Show the full log of the last scan?' && antivirus_try last-log || :
        else
          printf 'Virus protection is not turned on, so there is nothing to report yet.\n'
        fi
        ;;
      9)
        if antivirus_installed; then
          printf '\nQuarantine\n\n'
          antivirus_try quarantine list
          printf '\n  1) Move threats found by the last scan into quarantine\n  2) Restore a file from quarantine\n  3) Permanently delete everything in quarantine\n  0) Back\n\nChoose an option: '
          IFS= read -r q_choice || continue
          case "$q_choice" in
            1) antivirus_try quarantine add ;;
            2)
              printf 'Number of the file to restore: '
              IFS= read -r q_number || continue
              antivirus_try quarantine restore "$q_number"
              ;;
            3) antivirus_confirm 'Permanently delete all quarantined files?' && antivirus_try quarantine empty || : ;;
            *) ;;
          esac
        else
          printf 'Virus protection is not turned on.\n'
        fi
        ;;
      10)
        if antivirus_installed; then
          printf '\nThis removes ClamAV (unless other programs need it), its virus definitions,\n'
          printf 'the automatic scans, all scan logs and everything in quarantine.\n'
          antivirus_confirm 'Remove virus protection completely?' && antivirus_try remove || :
        else
          printf 'Virus protection is not turned on, so there is nothing to remove.\n'
        fi
        ;;
      0|'') return 0 ;;
      *) printf 'Choose an option from 0 to 10.\n' ;;
    esac
  done
}

# Interactive setup needs a terminal even when standard input is closed.
if [ "$#" -eq 0 ] && [ ! -t 0 ]; then
  if ( : < /dev/tty ) 2>/dev/null; then
    exec < /dev/tty
  else
    printf 'Interactive setup requires a terminal. Run sh install.sh install for a direct installation.\n' >&2
    exit 1
  fi
fi

while [ "$#" -eq 0 ]; do
  printf '\n============================================\n'
  printf '          Welcome to Ringmeow™\n'
  printf '============================================\n'
  printf 'Setup assistant version %s\n\n' "$setup_version"
  printf 'Bring your WhatsApp calls to your SIP phones.\n\n'
  printf 'This setup assistant will help you install,\nupdate and maintain Ringmeow.\n\n'
  printf '  1) Install, upgrade or repair\n  2) Back up your settings\n  3) Restore a backup\n  4) Uninstall Ringmeow\n  5) Run health diagnostics\n  6) Configure operating system updates\n  7) Network and IP address\n  8) Check firewall\n  9) Change the computer name (hostname)\n 10) Change your Linux user password\n 11) Security and virus protection\n 12) Start-up logo\n  0) Exit\n\n'
  printf '© Ringmeow.com · Ringmeow™ is a trade mark of the Ringmeow project\nWhatsApp is a trade mark of WhatsApp LLC\nChoose an option: '
  IFS= read -r choice || { printf '\nInput closed; setup cancelled.\n' >&2; exit 1; }
  choice=$(printf '%s' "$choice" | LC_ALL=C sed 's/^[[:space:]]*//;s/[[:space:]]*$//')
  case "$choice" in
    1) set -- install ;;
    2)
      file=$(backup_file) || exit 0
      set -- backup "$file"
      ;;
    3)
      printf 'Backup file to restore: '
      IFS= read -r file || exit 0
      if [ -n "$file" ]; then
        printf 'SIP phone or PBX IP if missing from the backup (Enter to use the backup, or type local): '
        IFS= read -r sip_device || exit 0
        set -- restore "$file"
        case "$sip_device" in
          local|LOCAL) set -- "$@" --local-only ;;
          '') ;;
          *) set -- "$@" "$sip_device" ;;
        esac
        printf 'Use a free port if a port from the backup is busy? [y/N] '
        IFS= read -r free_ports || exit 0
        case "$free_ports" in y|Y|yes|YES) set -- "$@" --available-ports ;; esac
      fi
      ;;
    4)
      printf '\nUninstall Ringmeow\n\n'
      printf '  1) Keep settings and uninstall\n  2) Back up settings and uninstall\n  3) Delete everything and uninstall\n  0) Back\n\n'
      printf '© Ringmeow.com\nChoose an option: '
      IFS= read -r choice || exit 0
      case "$choice" in
        1) printf 'Keep settings and uninstall Ringmeow? [y/N] '; IFS= read -r confirm || exit 0; case "$confirm" in y|Y|yes|YES) set -- uninstall ;; esac ;;
        2)
          file=$(backup_file) || exit 0
          printf 'Back up settings and uninstall Ringmeow? [y/N] '
          IFS= read -r confirm || exit 0
          case "$confirm" in y|Y|yes|YES) set -- uninstall --backup "$file" ;; esac
          ;;
        3) set -- uninstall --purge ;;
        0|'') ;;
        *) printf 'Choose 0, 1, 2, or 3.\n' ;;
      esac
      ;;
    5) health_diagnostics ;;
    6) configure_os_updates; nightly_record ;;
    7) network_review ;;
    8) firewall_review; nightly_record ;;
    9) change_hostname ;;
    10) change_linux_password ;;
    11) antivirus_menu; nightly_record ;;
    12) boot_logo_menu ;;
    0) printf '\nThank you for using Ringmeow. Goodbye!\n'; exit 0 ;;
    '') continue ;;
    *) printf 'Choose an option from 0 to 12.\n' ;;
  esac
done

backup_restore() {
    if [ "$1" = backup ]; then
      [ "$#" -eq 2 ] || usage
    else
      [ "$#" -ge 2 ] && [ "$#" -le 4 ] || usage
    fi
    command -v python3 >/dev/null || { printf 'Install Python 3 to use backup and restore.\n' >&2; exit 1; }
    name=ringmeow
    # RINGMEOW_DASHBOARD_PORT overrides the port.
    if [ -z "${RINGMEOW_DASHBOARD_PORT:-}" ]; then
      dashboard_port=$(run_as_root python3 -c 'import json, sys; print(json.load(open(sys.argv[1]))["webPort"])' "/run/$name/connection.json" 2>/dev/null || true)
      if [ -n "$dashboard_port" ]; then
        export RINGMEOW_DASHBOARD_PORT="$dashboard_port"
      fi
    fi
    dashboard_mode=$(run_as_root python3 -c 'import json, sys; print(json.load(open(sys.argv[1]))["adminMode"])' "/run/$name/connection.json" 2>/dev/null || true)
    case "$dashboard_mode" in
      https)
        cert_path=/var/lib/$name/tls/loopback.crt
        run_as_root test -f "$cert_path" || cert_path=/var/lib/$name/tls/server.crt
        RINGMEOW_LOCAL_CERT=$(run_as_root openssl x509 -in "$cert_path" -outform PEM)
        export RINGMEOW_LOCAL_CERT ;;
      https-mtls) echo "Use the Dashboard with your client certificate for backup or restore." >&2; exit 1 ;;
      *) unset RINGMEOW_LOCAL_CERT ;;
    esac
    python3 -c "$(cat <<'PYTHON'
import getpass
import ssl
from urllib.request import HTTPSHandler
import http.cookiejar
import os
from html.parser import HTMLParser
from pathlib import Path
import sys
from urllib.error import HTTPError, URLError
from urllib.parse import urlencode
from urllib.request import HTTPCookieProcessor, HTTPRedirectHandler, ProxyHandler, Request, build_opener
from uuid import uuid4


class FormToken(HTMLParser):
    value = None
    next_address = None

    def handle_starttag(self, tag, attrs):
        attrs = dict(attrs)
        if tag == "a" and attrs.get("class") == "button":
            self.next_address = attrs.get("href")
        if tag == "input" and attrs.get("name") == "token":
            self.value = attrs.get("value")


class LocalRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        if not newurl.startswith(base + "/"):
            raise ValueError("The Dashboard redirected away from its local address.")
        return super().redirect_request(req, fp, code, msg, headers, newurl)


def request(path, fields=None, content_type="application/x-www-form-urlencoded"):
    body = urlencode(fields).encode() if isinstance(fields, dict) else fields
    return client.open(Request(base + path, data=body, headers={"Content-Type": content_type}), timeout=120)


def multipart(fields, data):
    boundary = uuid4().hex
    parts = [
        f'--{boundary}\r\nContent-Disposition: form-data; name="{name}"\r\n\r\n{value}\r\n'.encode()
        for name, value in fields.items()
    ]
    parts.extend((
        f'--{boundary}\r\nContent-Disposition: form-data; name="backup"; filename="restore.ringmeow-backup"\r\n'
        'Content-Type: application/octet-stream\r\n\r\n'.encode(),
        data, f'\r\n--{boundary}--\r\n'.encode(),
    ))
    return b"".join(parts), f"multipart/form-data; boundary={boundary}"


action, filename, *sip_options = sys.argv[1:]
path = Path(filename)
limit = 64 << 20
try:
    port = int(os.environ.get("RINGMEOW_DASHBOARD_PORT", "8443"))
    if not 1 <= port <= 65535:
        raise ValueError("Invalid local Dashboard port.")
    cert = os.environ.get("RINGMEOW_LOCAL_CERT")
    scheme = "https" if cert else "http"
    base = f"{scheme}://127.0.0.1:{port}"
    cookies = http.cookiejar.CookieJar()
    tls_context = ssl.create_default_context(cadata=cert)
    if cert:
        tls_context.verify_flags |= ssl.VERIFY_X509_PARTIAL_CHAIN
    client = build_opener(ProxyHandler({}), HTTPCookieProcessor(cookies), LocalRedirect(), HTTPSHandler(context=tls_context))
    if action == "backup" and (path.exists() or path.is_symlink()):
        raise ValueError("The backup destination already exists.")
    if action == "restore":
        with path.open("rb") as source:
            data = source.read(limit + 1)
        if not 0 < len(data) <= limit:
            raise ValueError("The backup file is empty or exceeds 64 MiB.")
        if input("Replace the current Ringmeow data? Type yes to continue: ") != "yes":
            raise ValueError("Restore cancelled.")

    with request("/login") as response:
        page = response.read().decode()
    parser = FormToken()
    parser.feed(page)
    if not parser.value:
        raise ValueError("Could not find the Dashboard sign-in token.")
    password = getpass.getpass("Dashboard admin password: ")
    code = getpass.getpass("Authenticator or recovery code (Enter if disabled): ") if 'name="code"' in page else ""
    with request("/login", {"token": parser.value, "password": password, "code": code}) as response:
        if response.geturl() != base + "/":
            raise ValueError("Dashboard sign-in did not complete.")
    try:
        passphrase = getpass.getpass("Backup passphrase: ")
        fields = {"token": parser.value, "password": password, "passphrase": passphrase}
        if action == "backup":
            fields["confirm-passphrase"] = getpass.getpass("Confirm backup passphrase: ")
            with request("/backup", fields) as response:
                if response.headers.get_content_type() != "application/octet-stream":
                    raise ValueError("The Dashboard did not return a backup file.")
                data = response.read(limit + 1)
            if not 0 < len(data) <= limit:
                raise ValueError("The Dashboard returned an invalid backup size.")
            fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
            try:
                with os.fdopen(fd, "wb") as destination:
                    destination.write(data)
            except OSError:
                path.unlink()
                raise
            print(f"Encrypted backup written to {path}")
        else:
            fields["replace"] = "yes"
            for option in sip_options:
                if option == "--available-ports":
                    fields["restore-free-ports"] = "yes"
                elif option == "--local-only":
                    fields["restore-local-only"] = "yes"
                else:
                    fields["restore-sip-device"] = option
            body, content_type = multipart(fields, data)
            with request("/restore", body, content_type) as response:
                if response.status != 202:
                    raise ValueError("The Dashboard did not accept the restore.")
                result = FormToken()
                result.feed(response.read().decode())
            print("Restore accepted. Ringmeow will restart to apply it.")
            if result.next_address:
                print(f"Dashboard after restart: {result.next_address}")
    finally:
        try:
            request("/logout", {"token": parser.value}).close()
        except (URLError, OSError):
            pass
except HTTPError as error:
    text = error.read().decode(errors="replace")
    from html import unescape
    import re
    message = re.search(r'<[^>]+class="[^"]*(?:alert|message|error)[^"]*"[^>]*>([^<]+)', text)
    if message:
        reason = unescape(message.group(1)).strip()
        if "No LAN SIP device is configured" in reason:
            reason = "The backup has no LAN SIP device IP address. Choose Restore again and enter your phone or PBX IP, or type local to keep SIP on this computer."
        sys.exit(reason)
    sys.exit(f"Dashboard request failed (HTTP {error.code}).")
except (ValueError, OSError, URLError, EOFError) as error:
    sys.exit(str(error))
PYTHON
)" "$@"
}

case "${1:-}" in
  install)
    [ "$#" -le 2 ] || usage
    if ! architecture=$(dpkg --print-architecture 2>/dev/null); then
      printf 'This installer requires a Debian-based Linux system.\n' >&2
      exit 1
    fi
    case "$architecture" in
      amd64|arm64) asset=Ringmeow.deb ;;
      *)
        printf 'Ringmeow supports amd64 and arm64 Debian-based Linux. This system reports %s.\n' "$architecture" >&2
        if [ "$architecture" = armhf ]; then
          printf 'On a compatible Raspberry Pi, use 64-bit Raspberry Pi OS.\n' >&2
        fi
        exit 1
        ;;
    esac
    if [ "$#" -eq 2 ]; then
      package=$2
      if [ ! -f "$package" ]; then
        printf 'Package not found: %s\n' "$package" >&2
        exit 1
      fi
    else
      command -v curl >/dev/null || { printf 'Install curl or provide a local Debian package.\n' >&2; exit 1; }
      download_dir=$(mktemp -d)
      package="$download_dir/Ringmeow.deb"
      releases=https://github.com/Ringmeow/Ringmeow/releases
      latest=$(curl --proto '=https' --proto-redir '=https' -fsSL --retry 3 -o /dev/null -w '%{url_effective}' "$releases/latest")
      case "$latest" in
        https://github.com/Ringmeow/Ringmeow/releases/tag/*)
          releases=${latest%/tag/*}
          tag=${latest#"$releases/tag/"}
          ;;
        *) printf 'Unexpected Ringmeow release address.\n' >&2; exit 1 ;;
      esac
      case "$tag" in
        ''|*[!a-zA-Z0-9._-]*) printf 'Could not identify the latest Ringmeow release.\n' >&2; exit 1 ;;
      esac
      release="$releases/download/$tag"
      request=$(date +%s)
      curl --proto '=https' --proto-redir '=https' -fsSL --retry 3 -o "$package" "$release/$asset?setup=$request"
      checksum=$(curl --proto '=https' --proto-redir '=https' -fsSL --retry 3 "$release/$asset.sha256?setup=$request")
      printf '%s\n' "$checksum" | grep -Eq '^[0-9a-f]{64}$' || { printf 'Invalid package checksum.\n' >&2; exit 1; }
      if checksum_output=$(printf '%s  %s\n' "$checksum" "$package" | sha256sum -c - 2>&1); then
        printf 'Checking package integrity...... PASSED\n'
      else
        printf 'Checking package integrity...... FAILED\n%s\n' "$checksum_output" >&2
        exit 1
      fi
      curl -q --proto '=https' --proto-redir '=https' -fsSL --retry 3 --max-filesize 2097152 -o "$download_dir/bundle.json" "$release/$asset.sigstore.json"
      verify_release
      chmod 0755 "$download_dir"
      chmod 0644 "$package"
    fi
    package=$(realpath -- "$package")
    case "$(dpkg-deb -f "$package" Package)" in
      ringmeow) ;;
      *)
        printf 'Expected a Ringmeow Debian package.\n' >&2
        exit 1
        ;;
    esac
    package_id=$(dpkg-deb -f "$package" Package)
    package_architecture=$(dpkg-deb -f "$package" Architecture)
    if [ "$package_architecture" != all ] && [ "$package_architecture" != "$architecture" ]; then
      printf 'This package is for %s. Download the Ringmeow package for %s.\n' "$package_architecture" "$architecture" >&2
      exit 1
    fi
    package_version=$(dpkg-deb -f "$package" Version)
    installed_version=$(dpkg-query -W -f='${db:Status-Status} ${Version}' "$package_id" 2>/dev/null || true)
    installed_status=${installed_version%% *}
    current_version=${installed_version#* }
    if [ "$installed_status" = installed ] && dpkg --compare-versions "$current_version" gt "$package_version"; then
      printf 'Installed version %s is newer than %s; refusing to downgrade.\n' "$current_version" "$package_version" >&2
      exit 1
    fi
    repair=false
    if [ "$installed_status" = installed ] && [ "$current_version" = "$package_version" ]; then
      if [ -t 0 ]; then
        printf 'Ringmeow %s is already present. Repair by reinstalling? Calls may be interrupted. Back up your settings first. [y/N] ' "$package_version"
        IFS= read -r choice || exit 0
        case "$choice" in y|Y|yes|YES) repair=true ;; *) exit 0 ;; esac
      fi
    fi
    # Express is for new installs only: on an upgrade or repair the questions
    # below skip whatever is already set up, so it would add nothing.
    if [ -t 0 ] && [ "$installed_status" != installed ]; then
      express_logo=no
      if boot_logo_method >/dev/null 2>&1 && ! run_as_root test -e "$boot_logo_state/off"; then express_logo=yes; fi
      printf '\nExpress setup: everything in one go, with the recommended answers.\n'
      printf '\nIt installs (only what this computer does not have yet):\n'
      printf '  - Ringmeow itself\n'
      printf '  - UFW, the firewall\n'
      printf '  - Fail2Ban, which blocks anyone who keeps guessing Dashboard passwords\n'
      printf '  - unattended-upgrades, which installs security updates automatically\n'
      [ "$express_logo" = no ] || printf '  - Plymouth, which shows the Ringmeow logo while the computer starts\n'
      printf '\nIt sets up:\n'
      printf '  - this computer as your home phone system, used just for Ringmeow\n'
      printf '  - the firewall, turned on: the Dashboard and SSH stay reachable\n'
      printf '  - Fail2Ban protection for Dashboard logins\n'
      printf '  - automatic security updates, but never automatic reboots, so calls are not cut off\n'
      printf '  - the name ringmeow, if this computer still has a factory name such as raspberrypi or debian\n'
      [ "$express_logo" = no ] || printf '  - the Ringmeow logo on the start-up screen\n'
      printf '  - a nightly check that everything is still purrrrfect (main menu option 5 shows it)\n'
      printf '\nAnything already set up on this computer is kept. Antivirus is not included (main menu option 11).\n'
      printf 'You can change all of this later from the main menu. Choose n to answer each question yourself.\n'
      printf 'Use Express setup? (recommended) [Y/n] '
      IFS= read -r choice || exit 0
      case "$choice" in ''|y|Y|yes|YES) express=yes ;; esac
    fi
    if [ -t 0 ] && [ "$installed_status" != installed ]; then
      printf '\nBefore you start: Ringmeow needs a computer just for itself.\n'
      printf 'It turns this computer into your home phone system (a PBX server) that runs all the time.\n'
      printf 'Setup will offer to turn on the firewall and to rename the computer to ringmeow.\n'
      printf 'Do not use a computer that is also used for other things, such as a family PC or another server.\n'
      printf 'A Raspberry Pi, a spare PC, or a virtual machine or container used only for Ringmeow is ideal.\n'
      printf 'Want full control instead? Install the Ringmeow.deb package yourself: it installs Ringmeow only.\n'
      printf 'Is this computer just for Ringmeow? [Y/n] '
      read_answer choice y || exit 0
      case "$choice" in
        ''|y|Y|yes|YES) ;;
        *)
          printf 'Nothing has been installed. Run setup again on a computer used only for Ringmeow,\n'
          printf 'or install the Ringmeow.deb package yourself: https://github.com/Ringmeow/Ringmeow#downloads\n'
          exit 0
          ;;
      esac
    fi
    if [ -t 0 ]; then check_ufw; fi
    if [ "$repair" = true ]; then
      run_as_root apt-get -o DPkg::Lock::Timeout=600 install -y --reinstall -- "$package"
    else
      run_as_root apt-get -o DPkg::Lock::Timeout=600 install -y -- "$package"
    fi
    printf 'Ringmeow %s package installation completed.\n' "$package_version"
    # Only into a safe folder, and put in place by rename (never through a link).
    if safe_root_dir "${setup_record%/*}" create; then
      run_as_root sh -c 'umask 022; t=$(mktemp "${1%/*}/.version.XXXXXX") && printf "%s %s\n" "$2" "$(date -u +%Y-%m-%dT%H:%MZ)" > "$t" && chmod 0644 "$t" && mv -fT "$t" "$1" || { rm -f -- "$t"; exit 1; }' sh "$setup_record" "$setup_version" || :
    fi
    add_login_message
    name=ringmeow
    if run_as_root systemctl is-active --quiet "$name.service"; then
      printf 'Health check: Ringmeow service is running.\n'
    else
      printf 'Health check: Ringmeow service is not running. Check sudo systemctl status %s.\n' "$name" >&2
    fi
    if [ -t 0 ]; then offer_fail2ban; offer_os_maintenance; offer_default_hostname; add_boot_logo; fi
    printf '\n'
    dashboard=$(run_as_root python3 -c 'import json, sys; p=json.load(open(sys.argv[1])); ip=p.get("adminLan"); print("https://%s:%d/" % (ip, p["webPort"]) if ip else "http://127.0.0.1:%d/" % p["webPort"])' "/run/$name/connection.json" 2>/dev/null || true)
    case "$dashboard" in
      https://*)
        printf 'Open your Ringmeow Dashboard in a browser on a device that can reach this server.\n'
        printf '  %s\n' "$dashboard"
        ;;
      http://*)
        printf 'Open your Ringmeow Dashboard in a browser on this server.\n'
        printf '  %s\n' "$dashboard"
        ;;
      *)
        printf 'Could not read the Dashboard address. Check the service with: sudo systemctl status %s\n' "$name"
        ;;
    esac
    if [ -t 0 ]; then turn_on_firewall; install_nightly_check; fi
    if run_as_root test -s "/var/lib/$name/secrets/admin-password"; then
      printf 'For a new installation, read the initial admin password on the server with:\n'
      printf '  sudo cat /var/lib/%s/secrets/admin-password\n' "$name"
    fi
    ;;
  uninstall)
    operation=remove
    case "${2:-}" in
      '') [ "$#" -eq 1 ] || usage ;;
      --backup)
        [ "$#" -eq 3 ] || usage
        backup_restore backup "$3"
        ;;
      --purge)
        [ "$#" -eq 2 ] || usage
        printf 'Permanently delete Ringmeow settings and linked-account data? Type DELETE to continue: '
        IFS= read -r confirmation || { printf 'Uninstall cancelled.\n'; exit 1; }
        if [ "$confirmation" != DELETE ]; then
          printf 'Uninstall cancelled.\n'
          exit 1
        fi
        if [ -L /var/lib/ringmeow ]; then
          printf 'Refusing to purge a symbolic link at %s.\n' /var/lib/ringmeow >&2
          exit 1
        fi
        operation=purge
        ;;
      *) usage ;;
    esac
    status=$(dpkg-query -W -f='${db:Status-Status}' ringmeow 2>/dev/null || true)
    case "$status:$operation" in
      installed:*|unpacked:*|half-installed:*|half-configured:*|config-files:purge)
        run_as_root apt-get -o DPkg::Lock::Timeout=600 "$operation" -y -- ringmeow
        ;;
    esac
    if run_as_root test -d "$boot_logo_state"; then
      boot_logo_run off forget && printf 'The Ringmeow start-up logo was removed.\n'
    fi
    # Before the nightly check, whose folder also holds the login note.
    if login_message_present; then
      if remove_login_message; then
        printf 'The Ringmeow login message was removed.\n'
      else
        printf 'Could not fully remove the Ringmeow login message (%s).\n' "$login_hook" >&2
      fi
    fi
    if run_as_root sh -c 'for f do [ -e "$f" ] || [ -L "$f" ] && exit 0; done; exit 1' sh "$nightly_dir" "$nightly_lib" "/etc/systemd/system/$nightly_unit.timer" "/etc/systemd/system/$nightly_unit.service"; then
      if remove_nightly_check; then
        printf 'The nightly check was removed.\n'
      else
        printf 'Could not fully remove the nightly check.\n' >&2
      fi
    fi
    if [ "$operation" = purge ]; then
      run_as_root rm -rf --one-file-system -- /var/lib/ringmeow
      printf 'Ringmeow and its local data were removed.\n'
    else
      printf 'Ringmeow has been uninstalled successfully.\n'
      printf 'Your Ringmeow settings and data have been preserved.\n'
      printf 'Preserved locations:\n'
      for location in /var/lib/ringmeow /var/lib/ringmeow-updater /var/lib/ringmeow-update-settings /var/lib/ringmeow-service-owner /var/lib/ringmeow-call.lock /etc/ringmeow; do
        if run_as_root test -e "$location"; then
          printf '  %s\n' "$location"
        fi
      done
      printf '\nReinstall Ringmeow to restore your previous setup.\n'
    fi
    ;;
  backup|restore)
    backup_restore "$@"
    ;;
  security-check)
    [ "$#" -eq 1 ] || usage
    security_check
    ;;
  boot-logo)
    # The start-up logo, for scripts and tests: sh install.sh boot-logo on|off|status
    [ "$#" -eq 2 ] || usage
    case "$2" in
      on) method=$(boot_logo_method) || { printf 'The start-up logo is not supported on this computer.\n' >&2; exit 1; }; boot_logo_turn_on ;;
      off) boot_logo_run off remember && printf 'The start-up logo is off from the next start.\n' ;;
      status) boot_logo_status ;;
      *) usage ;;
    esac
    ;;
  antivirus)
    # Optional virus protection, for scripts and tests: sh install.sh antivirus on
    shift
    case "${1:-}" in
      on) shift; antivirus setup "$@" ;;
      status|report|last-log|scan|schedule|realtime|update|quarantine|remove) antivirus "$@" ;;
      *) usage ;;
    esac
    ;;
  *) usage ;;
esac
