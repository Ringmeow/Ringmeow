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

usage() {
  printf 'Usage: %s install [PACKAGE.deb] | uninstall [--backup FILE | --purge] | backup FILE | restore FILE [SIP_IP|--local-only] [--available-ports] | security-check | antivirus on|status|report|scan quick|full|schedule on|off|realtime on|off|update|quarantine ...|remove\n' "$0" >&2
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
    IFS= read -r choice || return 0
    case "$choice" in
      ''|y|Y|yes|YES)
        if ! run_as_root apt-get install -y -- ufw; then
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

# The address the current SSH session comes from, if any.
ssh_client() {
  client=
  if [ -n "${SSH_CONNECTION:-}" ]; then
    client=$(printf '%s\n' "$SSH_CONNECTION" | awk '{print $1}')
  elif [ -n "${SUDO_USER:-}" ]; then
    # sudo usually drops SSH_CONNECTION; the login record still has the address.
    client=$(LC_ALL=C who -m 2>/dev/null | sed -n 's/.*(\([0-9A-Fa-f.:]*\)).*/\1/p' | head -n 1)
  fi
  client=${client#::ffff:}
  case "$client" in
    *[!0-9A-Fa-f.:]*|'') ;;
    *) printf '%s\n' "$client" ;;
  esac
}

# Whether an address is on a home (private) network or this computer.
home_address() {
  case "$1" in
    10.*|192.168.*|127.*|::1|[Ff][Ee][89AaBb]*|[Ff][CcDd]*) return 0 ;;
    172.*)
      second=$(printf '%s' "$1" | cut -d. -f2)
      case "$second" in *[!0-9]*|'') return 1 ;; esac
      [ "$second" -ge 16 ] && [ "$second" -le 31 ] ;;
    *) return 1 ;;
  esac
}

# Offer to turn on UFW, first allowing SSH from the home network (and from
# the address of the current SSH session, so it cannot lock anyone out).
# Ringmeow's own Dashboard and SIP rules are managed by the service.
turn_on_firewall() {
  [ -x /usr/sbin/ufw ] || return 0
  case "$(run_as_root env LC_ALL=C ufw status 2>/dev/null || true)" in
    'Status: inactive'*) ;;
    *) return 0 ;;
  esac
  ports=$(ssh_ports | tr '\n' ' ' | sed 's/ $//')
  client=$(ssh_client)
  outside=
  if [ -n "$client" ] && [ -n "$ports" ] && ! home_address "$client"; then
    outside=$client
  fi
  printf '\nThe firewall (UFW) is off.\n'
  printf 'When on, it blocks incoming connections you have not allowed. Ringmeow allows its Dashboard and the phones you approve.\n'
  if [ -n "$ports" ]; then
    printf 'SSH stays open on port %s from your home network only; repeated attempts are slowed down.\n' "$ports"
    if [ -n "$outside" ]; then
      printf 'You are connected from %s, outside your home network, so that address stays allowed too.\n' "$outside"
    fi
  else
    printf 'SSH is not in use on this computer, so no SSH rule is needed.\n'
  fi
  printf 'Turn on the firewall now? (recommended) [Y/n] '
  IFS= read -r choice || return 0
  case "$choice" in
    ''|y|Y|yes|YES) ;;
    *)
      printf 'The firewall stays off. You can turn it on later from main menu option 8 (Check firewall).\n'
      return 0
      ;;
  esac
  sources='10.0.0.0/8 172.16.0.0/12 192.168.0.0/16'
  if grep -qs '^IPV6=yes' /etc/default/ufw; then
    sources="$sources fe80::/10 fc00::/7"
  fi
  [ -z "$outside" ] || sources="$sources $outside"
  for port in $ports; do
    for source in $sources; do
      if ! run_as_root env LC_ALL=C ufw limit from "$source" to any port "$port" proto tcp comment 'Ringmeow (SSH)' >/dev/null; then
        printf 'Could not add the SSH rule for port %s from %s. The firewall stays off.\n' "$port" "$source" >&2
        return 0
      fi
    done
  done
  if run_as_root env LC_ALL=C ufw --force enable >/dev/null 2>&1 \
    && run_as_root env LC_ALL=C ufw status 2>/dev/null | grep -q '^Status: active'; then
    printf 'The firewall is on.'
    [ -z "$ports" ] || printf ' SSH is allowed on port %s from your home network.' "$ports"
    printf '\nTo see the rules: sudo ufw status. To turn it off: sudo ufw disable.\n'
  else
    printf 'The firewall could not be turned on here (some containers do not allow it). Nothing else was changed.\n' >&2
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
  IFS= read -r choice || return 0
  case "$choice" in y|Y|yes|YES) ;; *) return 0 ;; esac
  if ! run_as_root apt-get install -y -- unattended-upgrades; then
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
    IFS= read -r reboot_choice || reboot_choice=no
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
  IFS= read -r choice || return 0
  case "$choice" in y|Y|yes|YES) ;; *) return 0 ;; esac

  if ! run_as_root apt-get install -y -- fail2ban python3-systemd nftables; then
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
  for unit in "$name.service" apt-daily.timer apt-daily-upgrade.timer; do
    printf '%s: ' "$unit"
    systemctl is-active "$unit" || :
  done
  printf '\nPackage integrity (no output means no detected differences):\n'
  run_as_root dpkg -V "$name" || :
  printf '\nDisk space:\n'
  df -h / /var/lib 2>/dev/null || :
  printf 'Modified configuration files are not necessarily errors.\n'
}

network_review() {
  printf '\nNetwork configuration\n'
  if command -v ip >/dev/null 2>&1; then
    ip -brief address || :
    ip route show default || :
  fi
  if command -v nmcli >/dev/null 2>&1; then
    nmcli -f NAME,DEVICE,TYPE connection show --active || :
  fi
  if [ -n "${SSH_CONNECTION:-}" ] || [ -n "${SSH_TTY:-}" ]; then
    printf 'SSH session detected. Changing the address may disconnect you.\n'
  fi
  printf 'Recommended: reserve the current address in your router DHCP settings.\n'
  printf 'For Proxmox LXC, configure the address in Proxmox.\n'
  printf 'No network settings have been changed.\n'
}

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
  IFS= read -r confirm || return 0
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
  if ! DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends -- "$@"; then
    DEBIAN_FRONTEND=noninteractive apt-get update &&
      DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends -- "$@" || { rm -f "$before" "$after"; return 1; }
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
        DEBIAN_FRONTEND=noninteractive apt-get purge -y -- $packages && purged=yes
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
  printf '============================================\n\n'
  printf 'Bring your WhatsApp calls to your SIP phones.\n\n'
  printf 'This setup assistant will help you install,\nupdate and maintain Ringmeow.\n\n'
  printf '  1) Install, upgrade or repair\n  2) Back up your settings\n  3) Restore a backup\n  4) Uninstall Ringmeow\n  5) Run health diagnostics\n  6) Configure operating system updates\n  7) Review network / static IP address\n  8) Check firewall\n  9) Change the computer name (hostname)\n 10) Change your Linux user password\n 11) Security and virus protection\n  0) Exit\n\n'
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
    6) configure_os_updates ;;
    7) network_review ;;
    8) firewall_review ;;
    9) change_hostname ;;
    10) change_linux_password ;;
    11) antivirus_menu ;;
    0) printf '\nThank you for using Ringmeow. Goodbye!\n'; exit 0 ;;
    '') continue ;;
    *) printf 'Choose an option from 0 to 11.\n' ;;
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
            reason = "The backup has no LAN SIP device address. Choose Restore again and enter your phone or PBX IP, or type local to keep SIP on this computer."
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
    if [ -t 0 ] && [ "$installed_status" != installed ]; then
      printf '\nBefore you start: Ringmeow needs a computer just for itself.\n'
      printf 'It turns this computer into your home phone system (a PBX server) that runs all the time.\n'
      printf 'Setup will offer to turn on the firewall and to rename the computer to ringmeow.\n'
      printf 'Do not use a computer that is also used for other things, such as a family PC or another server.\n'
      printf 'A Raspberry Pi, a spare PC, or a virtual machine or container used only for Ringmeow is ideal.\n'
      printf 'Want full control instead? Install the Ringmeow.deb package yourself: it installs Ringmeow only.\n'
      printf 'Is this computer just for Ringmeow? [Y/n] '
      IFS= read -r choice || exit 0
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
      run_as_root apt-get install -y --reinstall -- "$package"
    else
      run_as_root apt-get install -y -- "$package"
    fi
    printf 'Ringmeow %s package installation completed.\n' "$package_version"
    name=ringmeow
    if run_as_root systemctl is-active --quiet "$name.service"; then
      printf 'Health check: Ringmeow service is running.\n'
    else
      printf 'Health check: Ringmeow service is not running. Check sudo systemctl status %s.\n' "$name" >&2
    fi
    if [ -t 0 ]; then offer_fail2ban; offer_os_maintenance; offer_default_hostname; fi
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
    if [ -t 0 ]; then turn_on_firewall; fi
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
        run_as_root apt-get "$operation" -y -- ringmeow
        ;;
    esac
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
