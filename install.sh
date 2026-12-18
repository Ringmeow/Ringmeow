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
  printf 'Usage: %s install [PACKAGE.deb] | uninstall [--backup FILE | --purge] | backup FILE | restore FILE [SIP_IP|--local-only] [--available-ports]\n' "$0" >&2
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
    printf '\nUFW is a firewall. When enabled, it uses rules to decide which incoming connections to allow.\n'
    printf 'Ringmeow manages rules for its Dashboard and approved SIP devices.\n'
    printf 'Installing UFW leaves it off so you can review your rules before enabling it.\n\n'
    printf 'Install UFW now? [y/N] '
    IFS= read -r choice || return 0
    case "$choice" in
      y|Y|yes|YES)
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
    'Status: inactive'*) printf 'UFW is installed and inactive. Ringmeow saves a Dashboard rule for when you enable UFW.\n' ;;
    *) printf 'UFW is installed. Its status could not be checked.\n' ;;
  esac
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
  printf 'Firewall activation and rule changes must be reviewed from a local console to avoid SSH lockout.\n'
  printf 'No firewall rules have been changed.\n'
  if run_as_root fail2ban-client status "ringmeow-dashboard" >/dev/null 2>&1; then
    printf 'Ringmeow Dashboard Fail2Ban protection: Enabled (active).\n'
  else
    offer_fail2ban
  fi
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
  printf '  1) Install, upgrade or repair\n  2) Back up your settings\n  3) Restore a backup\n  4) Uninstall Ringmeow\n  5) Run health diagnostics\n  6) Configure operating system updates\n  7) Review network / static IP address\n  8) Check firewall\n  9) Change the computer name (hostname)\n 10) Change your Linux user password\n  0) Exit\n\n'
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
    0) printf '\nThank you for using Ringmeow. Goodbye!\n'; exit 0 ;;
    '') continue ;;
    *) printf 'Choose an option from 0 to 10.\n' ;;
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
    if [ -t 0 ]; then offer_fail2ban; offer_os_maintenance; fi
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
    if [ -t 0 ] && [ -x /usr/sbin/ufw ]; then
      case "$(run_as_root env LC_ALL=C ufw status 2>/dev/null || true)" in
        'Status: inactive'*)
          printf '\nUFW is a firewall that controls which incoming connections the server accepts.\n'
          printf 'Ringmeow saves a rule for its Dashboard port. If you connect over SSH, allow your SSH port before enabling UFW.\n'
          printf 'For SSH on the default TCP port 22, run:\n'
          printf '  sudo ufw allow 22/tcp\n'
          printf 'If SSH uses a custom port, replace 22 with that port. Skip this rule if you do not use SSH.\n'
          printf 'Review the saved rules before enabling UFW:\n'
          printf '  sudo ufw show added\n'
          printf 'When you are ready to enable UFW, run this from the server console.\n'
          printf '  sudo ufw enable\n'
          ;;
      esac
    fi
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
  *) usage ;;
esac
