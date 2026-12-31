# Ringmeow

<img src="admin_assets/ringmeow-logo.svg" alt="Ringmeow logo" width="320">

[![OpenSSF Best Practices](https://www.bestpractices.dev/projects/18394/badge)](https://www.bestpractices.dev/projects/18394)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/Ringmeow/Ringmeow/badge)](https://scorecard.dev/viewer/?uri=github.com/Ringmeow/Ringmeow)

Ringmeow is an open-source, experimental bridge for incoming and outgoing WhatsApp voice calls. It runs on your own computer and rings a compatible SIP phone, softphone, or PBX when an allowed caller calls your linked WhatsApp account. Ringmeow waits for the SIP phone to answer before answering the WhatsApp call.

Use the web Dashboard to link your WhatsApp account, set up your SIP device, and choose which callers can ring through. The project uses an unofficial WhatsApp linked-device integration and is independent of WhatsApp and Meta.

**Download:** [download.ringmeow.com](https://download.ringmeow.com)  
**Install guide:** [www.ringmeow.com/#install](https://www.ringmeow.com/#install)

## Support Ringmeow

If Ringmeow is useful to you, a donation helps fund development, installer maintenance, and testing on Debian Linux and Raspberry Pi.

[**Donate to support Ringmeow**](https://ko-fi.com/ringmeow)

[Share feedback about Ringmeow](https://github.com/Ringmeow/Ringmeow/discussions/1)

## Getting started

Follow the [step-by-step Ringmeow setup guide](docs/SETUP.md) to install, pair WhatsApp, configure a SIP phone or softphone, and test calls.

## Downloads

Install or upgrade on a Debian PC (`amd64`) or a Raspberry Pi running 64-bit Raspberry Pi OS (`arm64`).

Before installing Ringmeow, update your operating system (review planned changes first on existing or shared hosts):

```sh
sudo apt update && sudo apt full-upgrade -y
```

Reboot if required. On a fresh or minimal installation (including Proxmox LXC), install the download prerequisites only if they are missing:

```sh
sudo apt install -y curl ca-certificates
```

If you are already logged in as root, omit `sudo` from the commands.

Then run the installer on a computer used only for Ringmeow (see [System requirements](#system-requirements)):

```bash
bash <(curl -fsSL https://install.ringmeow.com)
```

> **Stay safe:** only run install commands from ringmeow.com or Ringmeow's GitHub, and check the address is exactly `install.ringmeow.com`. A command from a website you don't trust can do anything to your computer. Want to look first? [Read the install script](https://github.com/Ringmeow/Ringmeow/blob/installer/install.sh) before you run it.

[Download Ringmeow.deb](https://download.ringmeow.com/Ringmeow.deb) for Debian on 64-bit Intel and AMD PCs (amd64) and 64-bit Raspberry Pi OS (arm64).

Installing the package yourself gives you full control: it installs Ringmeow only. It does not install or turn on the firewall, rename the computer, or offer the other setup steps; if UFW is already installed, Ringmeow still manages its own Dashboard and phone rules. The quick setup command checks the package's signature for you; with the package, check the download before installing it (the second command must say `Ringmeow.deb: OK`):

```sh
curl -fLO https://download.ringmeow.com/Ringmeow.deb
echo "$(curl -fsSL https://download.ringmeow.com/Ringmeow.deb.sha256)  Ringmeow.deb" | sha256sum -c
sudo apt install ./Ringmeow.deb
```

[Release notes, downloads and checksums](https://download.ringmeow.com)

## Windows and Windows Server using WSL 2 (experimental — still in testing)

Users of Windows and Windows Server versions supporting WSL 2 can try the same Debian package using Windows Subsystem for Linux (WSL 2). There is no native Windows installer. Testing so far has been on Windows 11; other Windows versions and Windows Server remain untested. WSL installation steps may vary by OS version; see Microsoft's installation guidance. Installation and local Dashboard access have been demonstrated; SIP registration, calls, audio, firewall enforcement, background operation and automatic startup/recovery are not yet validated. Do not rely on this setup for production or emergency calls. Obtain permission before installing on a managed computer.

1. Open Windows PowerShell as Administrator and run:

   ```powershell
   wsl --install -d Debian
   ```

2. Restart Windows if prompted. Open Debian from the Start menu. If Debian was not installed before the restart, repeat the install command. Create your Linux username and password when prompted.

   Update Debian inside its terminal before continuing:

   ```bash
   sudo apt update && sudo apt full-upgrade -y
   ```
3. Inside the Debian terminal, check that systemd is running (`ps -p 1 -o comm=` should return `systemd`). Install prerequisites only if missing:

   ```bash
   sudo apt install -y curl ca-certificates
   ```

4. Inside Debian, run the official installer and choose Install/Upgrade:

   ```bash
   bash <(curl -fsSL https://install.ringmeow.com)
   ```

5. Follow the installer prompts. UFW and Fail2Ban can be installed, and the installer offers to turn UFW on; leave Windows antivirus and firewall protection enabled. Check the result with `sudo ufw status`. Automatic Debian security updates are optional; avoid unattended OS reboots until automatic WSL recovery has been tested.
6. On the same Windows computer, open [https://localhost:8443](https://localhost:8443) in your browser (default port). Verify the local certificate before trusting it. Complete the new installation or restore flow and configure your admin password and MFA. Keep the Dashboard off the public internet.
7. Keep Debian open during testing. To reopen it, select Debian from Start or run `wsl -d Debian` in PowerShell. Check its status with `wsl -l -v`. To restart Debian, run `wsl --terminate Debian` followed by `wsl -d Debian` in PowerShell when no calls or updates are active. In our test, Linux `sudo reboot` required manually reopening Debian.

### WSL networking and troubleshooting

The installer may print a private WSL IP address that changes after restarting WSL. Localhost worked in our test even though direct access to the WSL IP was blocked. To diagnose this, run the following inside Debian:

```bash
hostname -I
sudo ss -lntp | grep 8443
sudo ufw status
```

In Windows PowerShell, replace the example IP address with the current Debian IP address:

```powershell
Test-NetConnection 172.20.182.102 -Port 8443
```

Alternatively, from inside Debian:

```bash
powershell.exe -Command "Test-NetConnection 172.20.182.102 -Port 8443"
```

Check `TcpTestSucceeded`. Do not disable antivirus or firewall protection to make the test pass. Localhost access does not establish that physical SIP phones can reach WSL. Mirrored networking, LAN SIP/RTP access and unattended Windows startup are still being investigated; no supported configuration is promised yet. See [Microsoft's WSL installation guide](https://learn.microsoft.com/en-us/windows/wsl/install) and [WSL networking documentation](https://learn.microsoft.com/en-us/windows/wsl/networking).

## Web filtering for schools and organisations

The official project addresses are [www.ringmeow.com](https://www.ringmeow.com) (website), [github.ringmeow.com](https://github.ringmeow.com) (public source repository), [install.ringmeow.com](https://install.ringmeow.com) (setup script) and [download.ringmeow.com](https://download.ringmeow.com) (release downloads).

Administrators can restrict the installer and download subdomains separately. These are redirects, not access controls: direct GitHub repository, raw script and release asset URLs remain accessible unless separately restricted. Apply your organisation's software installation and network policies as appropriate.

## System requirements

Ringmeow runs on 64-bit Debian (`amd64` or `arm64`) with systemd, including 64-bit Raspberry Pi OS. The same installer works on Debian desktop and server installations.

**Use a computer just for Ringmeow.** It turns the computer into your home phone system (a PBX server) that runs all the time, and setup offers to turn on the firewall and rename the computer to `ringmeow`. Do not install it on a computer that is also used for other things, such as a family PC or another server. A Raspberry Pi, a spare PC, or a virtual machine or container used only for Ringmeow is ideal.

| Setup | Suggested starting point |
| --- | --- |
| Debian PC or VM | Debian 12 or 13, 2 CPU cores or vCPUs, 2 GB RAM, and 10 GB of disk space |
| Raspberry Pi | Pi 4 or Pi 5 with 2 GB RAM or more, 64-bit Raspberry Pi OS Lite, and 16 GB or more of storage |

These are starting configurations for one installation, with space for the OS, updates, logs, and backups. They are not measured minimums. If you’re installing a graphical desktop, allow extra memory and disk space for it. Packaging and installation checks run on Debian 12 and Debian 13 for both architectures. Physical Raspberry Pi tests are pending. [Debian hardware guide](https://www.debian.org/releases/bookworm/amd64/ch03s04.en.html) · [Raspberry Pi OS guide](https://www.raspberrypi.com/documentation/computers/getting-started.html)

For a VM that connects to a SIP phone or PBX on your LAN, use bridged networking if available so both sides can reach each other. A headless server still needs internet access for WhatsApp and a browser on a device that can reach its Dashboard.

## Debian setup

Use **Software updates → Check for updates** in the Dashboard to compare the installed package with the latest release. On a clean Debian installation, **Install updates automatically** is enabled at 03:00 server local time. Change the time or turn it off from **Software updates**; existing preferences are preserved on upgrades. If a call is ringing or active at the scheduled time, Ringmeow checks again once the line is idle (within the same day). If the server is off at the scheduled time, the updater waits until the next day. The updater verifies both the new package and the exact installed version's rollback package before changing anything.

Run the setup command in [Downloads](#downloads). The menu lets you install or upgrade, back up, restore, or uninstall Ringmeow.

Quick setup verifies the release attestation before installing and cleans its own staging directory. The quick command leaves no script behind. For the individual commands below, save a copy with `curl -fsSLo install.sh https://install.ringmeow.com`. Your saved copy and local packages are kept. Only pass a local file you have independently verified.

| Task | Command |
| --- | --- |
| Install a local package | `sh ./install.sh install ./Ringmeow.deb` |
| Back up | `sh ./install.sh backup ringmeow.ringmeow-backup` |
| Restore | `sh ./install.sh restore ringmeow.ringmeow-backup` |
| Restore and allow a free port if a saved port is busy | `sh ./install.sh restore ringmeow.ringmeow-backup --available-ports` |
| Uninstall and keep your data | `sh ./install.sh uninstall` |
| Back up, then uninstall | `sh ./install.sh uninstall --backup ringmeow.ringmeow-backup` |
| Uninstall and delete local data after confirmation | `sh ./install.sh uninstall --purge` |

On supported Debian packages, interactive setup offers optional Fail2Ban protection for direct Dashboard connections. After five failed logins within ten minutes, it blocks new TCP connections from that IP to the host for 15 minutes. Ringmeow keeps running and calls still ring your phones. Only that address is blocked: normally one device on a home network, but every device that reaches the server through the same address, such as over a VPN, is blocked together. The block covers SSH and other TCP connections to the server (a phone app there that uses SIP over TCP or TLS is blocked too; SIP over UDP is not). Leave it disabled if clients reach the Dashboard through a shared proxy. Check the jail with `sudo fail2ban-client status ringmeow-dashboard`. To lift a block early, run `sudo fail2ban-client set ringmeow-dashboard unbanip <IP>` on the server's own console or from a device the server sees with a different address.

On a headless Linux server, open the Dashboard address printed by setup in your browser. The Debian Dashboard serves HTTPS and HTTP on port 8443 by default. Under **Connection and ports**, choose 80, 443, or another supported port. Custom ports share HTTP and HTTPS. On Debian, choosing 80 or 443 also enables the other standard port when available. The **Allow HTTP access** setting is enabled by default; disable it only while signed in over HTTPS. If the server uses the generated certificate, your browser may ask you to verify and trust it. On a fresh install, create the admin password in your browser from any network that can reach the Dashboard. The first visitor to complete setup sets the password. After setup, sign in with the password you created. Use HTTPS to encrypt browser traffic.

Interactive setup offers to install UFW if it is missing and then to turn it on; both default to Yes, on new installations and upgrades. Before turning UFW on, the installer finds your SSH ports, including a custom port, and allows them from any IP address, like the Dashboard, with repeated attempts slowed down (UFW `limit`), so you are not locked out. These rules are labelled `Ringmeow (SSH)`. To restrict SSH further, for example to your home network only, change these rules yourself with `sudo ufw`. Allow any other services you need with `sudo ufw allow`. Ringmeow saves scoped SIP signalling and RTP audio rules for approved devices even when UFW is inactive. If UFW is installed, Ringmeow opens the Dashboard TCP port to reachable networks, including VPNs. The rule is saved even while UFW is inactive and follows the Dashboard port when it changes. Main menu option 8 (Check firewall) offers to turn UFW on later. Automatic updates and non-interactive installs never change the firewall.

On a new install, **Install, upgrade or repair** offers **Express setup** (Enter for Yes): it lists what it installs and sets up, then gives every recommended answer in one go (firewall on with SSH open, Fail2Ban, automatic security updates without automatic reboots, rename from a factory name, start-up logo). Existing settings are kept; type `n` to answer each question yourself. The main menu shows the setup assistant's version, and health diagnostics (option 5) shows which version last installed or repaired Ringmeow.

On a Raspberry Pi, a Debian PC or a virtual machine, interactive setup adds the Ringmeow start-up logo (a Plymouth theme; the kernel command line or a GRUB drop-in gets `quiet splash`). It is skipped in containers, WSL and on Proxmox hosts, and never added by unattended installs or automatic updates. Main menu option 12 turns it off (and it stays off) or on; `sh ./install.sh boot-logo on|off|status` does the same. Each interactive install, upgrade or repair repairs it after a system upgrade. Turning it off or uninstalling restores the previous start-up settings and removes Plymouth if setup installed it.

**Upgrade the operating system (main menu option 13, advanced):** upgrades a Debian 12 computer to Debian 13, following Debian's own steps. It checks first (free space, half-installed packages, package sources that are not Debian's, which it leaves exactly as they are; a source counts as Debian's only if its package list is signed with Debian's own key, and the Debian 13 lists it switches to are checked the same way before anything is installed), asks you to make a backup and type `UPGRADE`, then runs by itself as a temporary service, so a dropped SSH connection doesn't stop it. It waits for a call in progress to finish, and automatic updates (Debian's and Ringmeow's) wait until the check after the restart has run, also if it stops part way. If the new package sources, the downloads or the planned upgrade turn out not to work before anything from Debian 13 is installed, it puts the Debian 12 package sources back and automatic updates go on again straight away. If it stops for any other reason after switching the package sources (a power cut, for example), or could not put them back, automatic updates stay paused until you choose option 13 again and it has finished. Calls may not work while it runs (about 20 to 60 minutes) and during the restart. Changes you made to settings files are kept. After the restart it checks that Ringmeow, the firewall, Fail2Ban, SSH and automatic updates are running again, then tidies up: downloaded files, packages no longer needed, settings left by packages it removed (only if you never changed them; others are kept and listed in the log), spare copies of package settings files the upgrade made (only exact copies of the package's own version; any other copy is left alone and listed in the log), and its own temporary files and service. Only the log stays: `/var/log/ringmeow-os-upgrade.log`. If something it checks is not running, automatic updates still go on again, and option 13 checks again once you have fixed it. If something stops it, option 13 carries on from where it stopped. Ringmeow can't be uninstalled while the upgrade or its check runs, or before the restart. Programs that became obsolete with the upgrade (no longer part of Debian 13) and are still installed after the tidy-up are listed, not removed; option 13 offers to remove them. Programs that were already obsolete before the upgrade are not listed. It is not offered in containers (other than LXC), WSL or on Proxmox or Umbrel hosts. Raspberry Pi OS doesn't support upgrading in place, so there option 13 explains Raspberry Pi's route instead: back up, write a new card, install Ringmeow and restore.

Interactive setup also adds a nightly check (`ringmeow-nightly-check.timer`, about 05:15; script in `/usr/local/lib/ringmeow-setup`, results in `/var/lib/ringmeow-setup`). It repairs the start-up logo if an update reset it and compares the firewall, Fail2Ban, automatic security updates and the Ringmeow service with what setup left switched on. It reports in health diagnostics and never changes those settings itself. Uninstall removes the timer, script and results.

The setup assistant also adds the **Welcome to Ringmeow** login message (`/etc/update-motd.d/60-ringmeow`), which shows the version and the Dashboard address at each console or SSH login on systems that show login messages from `/etc/update-motd.d` (Debian and Raspberry Pi OS do). Installing the Ringmeow package by itself does not change the login message: the package is just the software. A message that is already there is left as it is. To turn the message off, delete that file; upgrades and the setup assistant leave it deleted, including if you deleted it before version 1.0.18. Uninstall removes it.

**Network and IP address (main menu option 7):** shows this computer's IP address, whether it is automatic (DHCP) or static, the router, the DNS servers and the Dashboard address. On systems that use NetworkManager (such as Raspberry Pi OS), it can also make the current IP address static, change to a different IP address, or go back to automatic. Every change switches back by itself after about 2 minutes unless you keep it, so an SSH connection that drops always comes back. After changing to a different IP address, open the Dashboard at the new address, save your SIP network settings again in **Phones**, and change the Server on every phone. In containers, WSL and without NetworkManager it only shows the details; reserve the IP address in your router instead.

If the computer still has its factory name, such as `raspberrypi` or `debian`, interactive setup also offers to rename it to `ringmeow` (Yes by default), so it can be found as `ringmeow.local` on the home network. A name you chose is left alone, and so are containers such as Proxmox LXC, whose names are set where they are managed. Main menu option 9 changes the name at any time; give each Ringmeow computer its own name if you have more than one. Uninstall removes Ringmeow’s Dashboard, SIP and RTP rules and its Fail2Ban jail. UFW, its on or off setting, the `Ringmeow (SSH)` rules and Fail2Ban remain, so SSH stays reachable.

Full uninstall also purges Ringmeow’s local settings, data, and dedicated system account. Saved backups, downloaded installers, and system logs remain on the machine.

## Platform status

| Platform | Personal prototype |
| --- | --- |
| Windows / Windows Server (WSL 2, Debian) | Experimental; installation and localhost Dashboard demonstrated. SIP and unattended operation still in testing. |
| Debian Linux (amd64 and arm64) | One universal `Ringmeow.deb`. CI covers installation, Dashboard startup, encrypted backup and restore, firewall setup, and uninstall. Raspberry Pi hardware testing is pending. |

## Before you pair an account

Ringmeow is an experimental, independent project. It uses an unofficial WhatsApp linked-device integration and is unaffiliated with WhatsApp or Meta. WhatsApp can suspend or disable accounts for violations of its terms. Unofficial integrations can stop working if WhatsApp changes its service. Review the [applicable WhatsApp terms](https://www.whatsapp.com/legal/terms-of-service-uk/revisions/20250317/) before pairing and pair only an account you own or are authorised to link.

Ringmeow forwards call audio and caller ID to the SIP device you configure. Use a trusted device and network, and follow applicable privacy and consent requirements. SIP and audio traffic are unencrypted in UDP mode.

## License

© Ringmeow.com

Chief Ringing Officer: Misty the Cat 🐾

Ringmeow is licensed under [GNU GPL version 3](LICENSE). Its dependencies retain their own licenses. The Personal build includes the GPL-3.0 dependency `github.com/polymorfa/libsignal-protocol-go`.

## Features

- Link WhatsApp accounts by QR code and forward incoming voice calls to a compatible SIP phone, softphone, or PBX.
- Choose who can ring through with an allow list, a block list, and Do Not Disturb schedules.
- Give every home phone an extension and ring one phone from another, or all of them at once, without WhatsApp. Choose which phones ring for each WhatsApp account.
- Use shared SIP credentials or configure dedicated credentials for a linked account, and give SIP devices friendly names.
- Manage WhatsApp accounts and SIP registration from the dashboard. Protect dashboard sign-in with an admin password and optional authenticator MFA. The Dashboard signs out after 30 minutes without use (a page left open refreshing itself does not count) and 8 hours after signing in; signing in again returns to the section you were on. **Log out** signs you out on every device at once.
- Turn off **Advanced** at the bottom of the menu for a simple view with only the pages you use every day; **Choose pages** says which. It tidies the menu and nothing else: hidden pages keep working, and anything that needs attention still shows on the main page. A new installation is asked once, after the setup guide.
- Let others in your home use the Dashboard without your admin password: set a **household password** under **Passwords**. Whoever signs in with it sees the main page and the pages ticked under **Choose pages**, and Ringmeow refuses everything else, links and forms included. If Voicemail is one of them, they see the messages of every account without a PIN. It needs no two-step code. Changing it, or turning it off, signs them out.
- Forgot the admin password? Select **Forgot your password?** on the sign-in page, then **Get a code**. The code is kept on the server for 15 minutes in a file only an administrator can read (Debian: `sudo cat /var/lib/ringmeow/state/password-reset-code`; elsewhere `password-reset-code` in the folder with Ringmeow's database), and works once. If the e-mail settings under **Alerts** are filled in, it is also e-mailed to the address there. Anyone who can read that mailbox could use the code, so turn on two-step verification, which stays on after a reset, or untick **E-mail me a code** under **Passwords**. Resetting signs out everyone who used the old password.
- Back up and restore settings, credentials, and linked sessions with a passphrase-encrypted backup.
- See your recent WhatsApp calls on the Dashboard and what happened to each one: answered, not answered, blocked, silenced by Do Not Disturb, or no phone online.
- See a Dashboard warning when a linked WhatsApp account stays disconnected, and optionally ring your SIP phones or receive an encrypted e-mail alert.
- Get e-mails about missed and blocked calls, a daily or weekly call list, phones that go offline and installed updates.
- Take a voicemail message when nobody answers a WhatsApp call, listen in the Dashboard and get it by e-mail.
- Get an encrypted backup by e-mail every week or month.
- Use the Dashboard in light or dark mode.
- Send each call, and how many voicemail messages are waiting, to your home automation, such as Home Assistant, with a webhook, and read Ringmeow's latest messages on the Dashboard's Log page.
- Install verified updates automatically or from the Dashboard, view system information, and restart or shut down the machine from the Dashboard on Debian installations.

## Docker Compose development environment

Docker Compose builds Ringmeow directly from the source checkout using the `Dockerfile`. It does not use `Ringmeow.deb` or `install.sh`. The Debian automatic updater applies only to native `.deb` installations. To update a Compose installation, rebuild the image from the desired source version and recreate the container.

1. In your local checkout, create `private/state`, `private/config`, `private/secrets`, and `private/tls`. Give UID 10001 access to the files it mounts and write access to `private/state`. Keep secrets and private keys at mode 0600, directories at 0700, and the parent protected. Generate `private/secrets/session-key`, `sip-password`, and `admin-password` independently with `openssl rand -hex 32`. Keep the session key in separate custody from the encrypted backups.
2. Put the LAN server certificate and key in `private/tls/server.crt` and `server.key`. Include the chosen IP address or hostname in the SAN and establish trust on the browser and SIP device or PBX for SIP TLS. If the SIP leg needs a new outbound TLS connection, the SIP device or PBX certificate must also be verifiable by Ringmeow. An optional `private/tls/fritz-ca.crt` supplies a dedicated trust anchor for that connection. Put only the public client-issuing CA certificate in `private/tls/admin-ca.crt`. Issue an admin certificate with the client-auth EKU and import its certificate and private key into the admin browser. Keep the client private key and CA signing key off the Ringmeow host.
3. Populate `private/config/allowlist.json` with explicit callers, or start with `[]`. Example structure (fixture identities only):

   ```json
   [
     {"lid": "123456789012345", "username": "friend"},
     {"phone": "+442012345678"}
   ]
   ```

   At the next start Ringmeow moves the list into its encrypted database and deletes the file. Ringmeow reads these files only once, to start a list: after that, make changes in the Dashboard. A file placed in the folder later is not read, and the Dashboard shows a notice until you delete it. For LID-only callers, obtain the stable account identifier independently. The current UI deliberately omits a caller discovery view.

4. Before binding a LAN IP address, configure the host firewall to admit TCP 8443 only from your admin device, TCP 5060 only from the SIP device or PBX, and UDP 17000–17015 only from the SIP device or PBX. In isolated `udp-lab` mode use UDP 5060 instead. Do not add a router port forward. Set `RINGMEOW_BIND` to the Ringmeow host's reserved LAN IPv4, `RINGMEOW_FRITZ_IP` to the SIP device or PBX's LAN IPv4, and optionally `RINGMEOW_SIP_USER` to the numeric extension. If port 5060 is occupied, set `RINGMEOW_SIP_PORT` to a free port and use that same port in your firewall and SIP registrar settings.
5. Build with `docker compose build`. Run `./scan.sh ringmeow:local` with govulncheck and Trivy installed. Start with `docker compose up -d --remove-orphans` only after the firewall and TLS trust are configured. Set up the SIP device or PBX SIP provider account against the LAN bind IP address and configured user and password, and route it to one spare handset. Verify Digest SHA-256, certificate trust, reverse-direction INVITE delivery and SRTP on the installed PBX firmware. There is no automatic downgrade.
6. Visit HTTPS port 8443 with the admin client certificate. Select **Pair WhatsApp** and scan the QR code from **Linked devices** in the account you want to link.

## Dashboard access

By default, the dashboard serves HTTP at `http://<Ringmeow-host-IP>:8443/`. With a usable server certificate, it also serves HTTPS on the same port at `https://<Ringmeow-host-IP>:8443/`. Use the IP address of the machine running Ringmeow and the configured dashboard port if you changed it.

For HTTPS, place `server.crt` and `server.key` in the private TLS directory. The certificate must cover the IP or hostname you use, and the browser must trust its issuer. HTTPS does not require a browser client certificate by default.

Settings use the `RINGMEOW_` names. Administrators can set `RINGMEOW_ADMIN_MODE` in the Compose environment to pin `http`, `https`, `both`, or `https-mtls`. The last mode also requires an admin CA and browser client certificate. All modes use the same dashboard port and password/MFA settings. **Connection and ports** lets you change the web and SIP ports. Ringmeow saves them and restarts. Update the SIP registrar port on your SIP device and any host firewall rules tied to the previous ports. Initially, `RINGMEOW_WEB_PORT` and `RINGMEOW_SIP_PORT` set the defaults. Keep the dashboard on a trusted LAN or limit access to your VPN. HTTP does not encrypt browser traffic. These settings do not change encrypted storage or SIP transport.

The Dashboard is light. **Appearance**, at the bottom of the menu, changes it to **Dark**, or to **Automatic**, which follows your phone or computer, for the browser you are using.

## Call forwarding

**Call forwarding** offers allow-list-only mode and **Allow all calls except blocked callers**. The block list takes priority in both modes and checks the caller’s visible phone number and WhatsApp LID when available. If only an LID is known, add that LID to block the caller. For group calls the rules apply to the caller who started the group call. Both modes forward supported incoming voice calls. In the allow-list mode, tick **Send everyone else to voicemail** to let other callers leave a message without ringing your phones; blocked callers never can. Each linked WhatsApp/SIP account can inherit the global policy (the default), use its own allow list or allow all nonblocked callers. Global and account block lists always override allow rules and Important caller flags.

### Install a software update from the Dashboard

Open **Software updates**, select **Check for updates**, then choose **Install update** if a newer release is available. Debian checks the signed package and a rollback copy before installing, then restarts Ringmeow. The Dashboard shows an **Updating Ringmeow** page that follows the update and reloads by itself when Ringmeow is back; sign in again if asked. After an upgrade, a **What's new** note on the overview sums up the changes until you choose **Got it**. The Debian package includes the verifier. Scheduled updates remain optional. For an offline upgrade, download `Ringmeow-INSTALLED-to-NEW.tar` for your installed version from the latest release's assets and choose **Upgrade from file**. See the [verification and restore guide](docs/SETUP.md#signed-offline-updates).

## Connect a SIP device

1. In the Ringmeow dashboard, open **Set up a SIP device** for the registrar IP address, port, transport, and allowed device IP address.
2. Add a SIP account to your home phone, softphone, or PBX. Enter the same configured SIP username for the username and authentication name, and use the matching SIP password. The shared credentials are managed under **Passwords**. Dedicated credentials are managed under the linked account’s **SIP settings**.
3. Select G.711 A-law (PCMA) or G.711 μ-law (PCMU) and match the configured SIP and media modes. New Debian installs default to SIP over UDP with RTP. In **Connection and ports**, choose **TLS (encrypted SIP)** for SIP TLS and SDES-SRTP. Upgrades keep the existing transport until you change it. On Debian, UDP defaults to MD5 Digest for compatibility with softphones such as Zoiper. TLS uses SHA-256 Digest. Administrators can set `RINGMEOW_SIP_LAB_MD5=0` to require SHA-256 Digest on UDP.
4. Choose which phones may connect under **Set up a SIP device**:
   - **Any phone on my home network** (recommended, the default for new setups): any device on the network of Ringmeow's SIP address that logs in with a valid SIP username and password is accepted. You do not need its IP address, and it keeps working when the router gives it a new one. The network must be private and between a /16 and a /30. Give each phone its own SIP login: phones sharing one login take turns as the line's phone.
   - **Only these IP addresses** (stricter): enter the private IP addresses of the phones or PBX. Choose this for a PBX with a fixed IP address, a VPN, or a network shared with people you do not trust. Existing installations keep this mode until you change it.

   With **Only these IP addresses**, **Add a phone** accepts a login from anywhere on the home network for 10 minutes, then saves the first phone that logs in with a correct password and closes again. On Debian and with the managed Docker firewall, Ringmeow updates the firewall itself. Apply matching host firewall rules if your installation manages them manually.
5. Wait for the phone to show **Online**, pair the receiving WhatsApp account, press **Ring my phones** on the Dashboard to check it rings (answer it to hear a cat meow), then make a voice call from an allowed caller. Check ringing and audio both ways.

## Outgoing WhatsApp calls

Outgoing voice calls are enabled on new installations. The shared SIP line starts disabled. Upgrades and restores preserve both preferences. In the Dashboard, open **Outgoing WhatsApp calls**, review the setting, and enter your current admin password. Select a dialling country to use full national numbers, including the area code where needed. For example, **United Kingdom** accepts UK numbers such as `07400123456`, and **United States** accepts 10-digit numbers such as `2025550143`. International numbers starting with `+` or `00` work with any selection. Have the approved SIP device register with its Ringmeow credentials before calling. Configure the SIP phone or PBX to select the Ringmeow line for that call.

A phone calls out from the WhatsApp account that rings on it. If several accounts ring on it, choose which one it calls from under **Outgoing calls**; until you do, it cannot call out. An account's own line always calls from that account. Ringmeow uses WhatsApp voice calling for this route. Keep your normal phone service for emergency calls.

## Extensions: calls between your phones

Every home phone has a short number of its own, its **extension**, such as 201 or 202. Ringmeow gives them out by itself, and shows them under **Phones**, where **Change extension** changes one. Nothing changes on the phone: it keeps signing in with its username, which can be dialled too. Dial an extension on another phone to talk within your home. These calls do not use WhatsApp, are not in Call history, and work with outgoing calls turned off. A WhatsApp call still rings the other phones meanwhile.

- **Add another phone:** under **Phones**, choose **Add another phone**. Ringmeow suggests a free extension, such as 201. Give the phone a name, choose or generate a SIP password, and enter the extension and password on the phone. Up to 20 phones can be added like this, besides the shared line and each account's own line.
- **Ring all phones:** dial **200**, and every other phone rings. The first to answer gets the call. Change the number, or leave it empty to turn this off, under **Phones**.
- **Which phones ring for WhatsApp calls:** under **WhatsApp accounts**, open **Phones that ring** and tick them. They all ring together, and the first to answer gets the call. The account's own line, or the shared line if it has none, always rings. A phone that rings for an account can also hear its voicemail.
- **Phones you already have** get an extension with the update and keep working without any change. Extensions have 2 to 6 digits and are never numbers people dial for help: 15, 17, 18, 000, 100 to 199, 900 to 999, 18000 and 116 with three more digits. If a phone already has the username 200, that phone rings, and there is no number for all phones until you choose one.
- Up to four calls between phones can go on at once. A phone that is already in one is busy for others in the house. Without the Debian package there are fewer ports for sound: one call between phones at a time, and up to four phones ring for a WhatsApp call.

A phone behind a PBX or a FRITZ!Box counts as one phone. Keep your normal phone service for emergency calls.

## Voicemail

Under **Voicemail**, tick **Take a message when nobody answers** to have Ringmeow answer WhatsApp calls that nobody took. It is off by default.

- **No home phone?** Turn voicemail on, or choose **Just voicemail** in the setup guide, which then leaves out the phone steps. Your mobile still rings first, and voicemail takes the calls nobody answers. As long as no phone is set up, the Dashboard does not ask for one.
- **Callers who are not on your allow list:** under **Call forwarding**, tick **Send everyone else to voicemail**. Your phones stay quiet for them, and they can leave a message. Without a message, the call is listed as blocked, as before. This also covers accounts with their own allow list.
- **For some accounts only:** open **More options** on the Voicemail page and untick a WhatsApp account, and it takes no messages. Its calls ring as they do without voicemail.
- **When it answers:** after 25 seconds, or 10, 15, 20, 30 or 40 if you prefer (**More options**). Your home phones and your mobile ring first. It also answers when no home phone is online, and while Do Not Disturb keeps your home phones quiet. Blocked callers and group calls never reach it. WhatsApp shows a call that voicemail took as answered on another device.
- **Your mobile phone in night mode:** on a mobile phone in night mode, such as an iPhone in Sleep or Do Not Disturb, WhatsApp can decline a call, which ends it for Ringmeow too (**Declined on another device** in Call history). Under **More options**, tick **My mobile phone is in night mode every night** and enter the hours. Voicemail then answers at once between them, before that happens, and your home phones do not ring. With several accounts, untick those this is not for. This has nothing to do with Do Not Disturb, which is for your home phones.
- **What callers hear:** a ready-made greeting, or your own of up to 60 seconds: choose a recording made on your phone or computer, or record one on the page (browsers allow the microphone only over HTTPS). Each WhatsApp account can have its own greeting; every other account uses the one for all accounts. After the beep they have up to 2 minutes; Ringmeow hangs up after 10 seconds of silence. If nothing is said, no message is kept.
- **On a home phone:** dial **1571** to listen (change the number, or turn this off, under **More options**). It says how many new messages there are and plays them newest first, with the caller's number and the time. Press **1** to hear a message again, **2** to keep it, **3** twice to delete it, **#** for the next one and ***** to stop. Names cannot be spoken, only numbers. A phone hears the messages of every account that rings on it. Only a phone that is signed in to Ringmeow gets through, and WhatsApp calls still come in meanwhile.
- **Change the greeting or PIN from the phone:** after the messages, press **4**. Then **1** is for the greeting (hear it, record a new one, or remove your recording) and **2** for the PIN (type a new one twice, or just **#** for none). A recording is played back to you first, and is used only if you press **1**. ***** goes back a step without changing anything. If the messages of several accounts are open, it first asks which account (the first nine; use the Dashboard for others). Without a PIN, anyone who can use the phone can do this; the Dashboard can undo it.
- **PIN:** give a WhatsApp account a PIN of 4 to 12 digits under **More options**, and its messages can be heard on a home phone only by whoever knows it. On a phone for several accounts the PIN also chooses whose messages you hear; **#** alone plays those without a PIN. A phone takes only the PINs of accounts that ring on it. After six wrong PINs the line waits 15 minutes. Whoever signs in to the Dashboard with the household password does not see the messages, greeting or settings of an account with a PIN; with the admin password you see everything.
- **Message light:** a phone that signs in to Ringmeow itself, such as a Yealink, lights up when there is a new message (SIP message waiting, sent without a subscription). On a Yealink, set **Account > Advanced > Voice Mail** to 1571 for its message key and leave **Subscribe for MWI** off. Phones behind a FRITZ!Box or PBX do not hear of it.
- **Messages** are on the Voicemail page, with a number in the menu for new ones. Play, download or delete them there. They are kept for 30 days (or 7, 14, 90 or 365), at most 100 of them, encrypted on this computer and left out of backups. Each one shows which line (WhatsApp account) was called, also when accounts share one SIP line. Your own greetings are in backups.
- **E-mail me each message as a sound file** sends each one with the e-mail settings under **Alerts**, to the address there or to a different address for each WhatsApp account. An e-mail that cannot be sent is tried again every 5 minutes for a day, also after a restart. A message that is e-mailed has no separate missed-call e-mail.
- While someone leaves a message, the line is busy for other calls. If your phone system has its own voicemail, make it wait longer than Ringmeow or turn one of them off.

Check the rules where you live: some places require that callers know they are being recorded. The ready-made greeting asks them to leave a message after the beep.

## Alerts

**Alerts** has five parts: **E-mail settings**, **Call history**, **Phones and updates**, **Backup by e-mail** and **WhatsApp disconnected**. Every e-mail is off until you tick it, and each option has a **Send a test** button. Save with your current admin password; a test button saves first.

### E-mail settings

Every e-mail is sent through your own e-mail account, straight from your Ringmeow; nothing passes through anyone else. Choose your **E-mail provider** (Gmail, iCloud Mail, Yahoo Mail, AOL Mail, BT Email, Brevo, SendGrid, Mailgun in the US or EU region, or SMTP2GO) and Ringmeow fills in the server, port and connection type. It also says what to use as username and password, and links to the provider's own help page. Choose **Other** to type the outgoing mail (SMTP) details yourself: **TLS** (usually port 465) or **STARTTLS** (usually port 587).

Many providers want an **app password**: a separate password made just for Ringmeow, so your normal password stays private. You can delete it at any time to stop Ringmeow sending. Outlook.com, Hotmail and Live addresses cannot be used, because Microsoft no longer lets apps send with a password; work Microsoft 365 accounts work only if the administrator allows SMTP sending.

The connection is always encrypted and the mail server's certificate is checked; Ringmeow never sends mail unencrypted. The SMTP password is stored in the encrypted settings database, included in encrypted backups, and never shown in the Dashboard. If you change the mail server or username, enter the password again: a saved password is never sent to a different server.

### Call history e-mails

- **E-mail me about each missed call**: straight after an incoming call nobody answered, saying who called, on which line, when and why (not answered, the caller hung up, no phone online, line busy or a video call). Tick **Also calls silenced by Do Not Disturb** to include those. If the mail server is unavailable, Ringmeow tries again after 1 and 5 minutes.
- **E-mail me when a blocked caller tries to call**: who tried, on which line and when.
- **Daily call list**: yesterday's calls at the time you choose (08:00 by default).
- **Weekly call list**: the 7 days before, on the day and at the time you choose (Monday 08:00 by default). It ends with a **Ringmeow health** check: each phone and WhatsApp account, online or not, and the free storage, with a warning when less than a tenth is free.

The lists come from Call history, oldest call first, with missed calls listed separately at the top and how long each answered call lasted. Without **Send the lists even when there were no calls**, a day or week without calls sends nothing. Each list sent is noted, so a restart does not send it again; if it cannot be sent, Ringmeow tries again every 15 minutes. Call history keeps the last 200 calls, and a list says so if earlier calls may be missing. E-mails are sent in the background and never hold up a call.

### Phones and updates

- **E-mail me when a phone goes offline**: when a phone that was online has not logged in to Ringmeow for 10 minutes, and again when it is back. Ringmeow sees whatever logs in to it: with a phone system such as a FRITZ!Box or a PBX, this is the box itself, not a handset behind it. The e-mail uses the name you gave the phone on the Phones page.
- **E-mail me when Ringmeow updates**: a few minutes after an update is installed and running, the new version and what's new. One e-mail per update.

### Backup by e-mail

Tick **E-mail me an encrypted backup** and choose a **backup password** of at least 12 characters. Ringmeow then e-mails you the same encrypted backup as under **Backup and restore**, every week or every month, and also the morning after you change a setting. **Send a backup now** sends one straight away.

- To use one, open **Backup and restore**, choose the file under **Restore a backup** and enter the backup password. WhatsApp may need linking again.
- **Keep the backup password somewhere safe, away from this computer.** Without it a backup cannot be opened, and nobody can recover it. Ringmeow does not keep the password itself, only the key made from it, in the encrypted settings database. A new password works for new backups only.
- Backups are made from 05:00 by this computer's clock, not while a call is in progress, and copying the settings never holds up a call that comes in. If one cannot be sent, Ringmeow tries again every 30 minutes.
- A backup larger than 18 MB is not e-mailed, because most mail providers refuse it; the Log says so.

### WhatsApp disconnected

While a linked WhatsApp account is disconnected, its WhatsApp calls cannot ring your phones. After two minutes, the Dashboard shows a red warning that names the account and says whether Ringmeow is reconnecting or the link was removed on the phone. A removed link stays in the warning until you pair that number again or remove that account. This also happens when WhatsApp ends the link itself, for example after the phone has been offline for a long time. If the number had its own SIP login, Ringmeow switches it off and keeps it: pair the same number again within 30 days and the login comes back, so the phone needs no new password. Removing the account deletes the login, and so does giving its username or password to another line before the number is paired again. A number on the shared line works again as soon as it is paired.

Under **Alerts**, you can also choose **Ring my phones**, **E-mail me**, or both. Both are off by default. Choose how long an account must stay disconnected before an alert is sent: 5, 10 (the default), 30 or 60 minutes. Each alert is sent once per disconnection.

- **Ring my phones** rings the SIP phones for that account, showing **WhatsApp offline** as the caller. Choose **Ring for** 15, 30 (the default), 45 or 60 seconds; your phone system may stop sooner, for example if it sends unanswered calls to voicemail. If someone answers, Ringmeow hangs up after two seconds; no audio is sent. Phones are not rung while Do Not Disturb applies.
- **E-mail me** sends an e-mail when an account disconnects and another when it connects again, using the e-mail settings above. If the mail server is unavailable, Ringmeow tries again every minute, up to five attempts in all.

Your admin password is asked for only when you change the e-mail settings or the backup password, not to tick a box or send a test. **Save and test** at the bottom sends a test e-mail and, if **Ring my phones** is ticked, rings the first linked account whose SIP phone is registered. It reports each result separately and says when one was left out.

## Webhook for calls

Under **Webhook for calls**, enter up to 3 addresses, one per line, tick the call events to send, and save with your current admin password. For each event, Ringmeow sends an HTTP POST with JSON to each address (best effort: see below). The events are:

- **Ringing** (`"event":"ringing"`): as soon as Ringmeow starts ringing your home phones for an incoming WhatsApp call. If a phone cannot be reached, **Ended** follows with the result.
- **Answered** (`"event":"answered"`): when a home phone answers it.
- **Ended** (`"event":"ended"`): for each call that appears in Call history, incoming or outgoing, with the result and duration. Calls that never ring your phones, such as blocked or silenced calls, send only this event. A call that left a message has the result `Left a voicemail`, and `duration` is then the length of the message.
- **Voicemail** (`"event":"voicemail"`): how many messages there are, each time that changes: one came in, or was played or deleted, in the Dashboard or on a phone. It is also sent once when Ringmeow starts and when you tick it, so a display at home starts with the right number.

Only **Ended** is ticked unless you choose otherwise, so webhooks set up before 1.0.22 keep receiving the same events in the same format, now with `event` and `call_id` added. A call that rings and is answered sends, in order:

```json
{"event":"ringing","call_id":"q3jx7dpl2kmy5cbf4tn6wvzr8a","time":"2026-12-24T18:28:50Z","direction":"incoming","caller":"Granny","number":"+447700900123","name":"Granny","line":"Home","duration":0}
{"event":"answered","call_id":"q3jx7dpl2kmy5cbf4tn6wvzr8a","time":"2026-12-24T18:28:56Z","direction":"incoming","caller":"Granny","number":"+447700900123","name":"Granny","line":"Home","duration":0}
{"event":"ended","call_id":"q3jx7dpl2kmy5cbf4tn6wvzr8a","time":"2026-12-24T18:30:11Z","direction":"incoming","caller":"Granny","number":"+447700900123","name":"Granny","line":"Home","result":"Answered","duration":75}
```

A **Voicemail** event is about your messages, not about one call. `new_messages` is how many you have not played yet and `messages` how many there are; `caller`, `number`, `name`, `line` and `duration` are about the newest one you have not played, and empty when you have played them all:

```json
{"event":"voicemail","call_id":"","time":"2026-12-24T18:31:02Z","direction":"incoming","caller":"Granny","number":"+447700900123","name":"Granny","line":"Home","duration":21,"new_messages":2,"messages":5}
```

`call_id` is random and the same in every event for one call, so you can match them up (if one WhatsApp group call rings more than one of your lines, each line has its own call ID), for example to replace a FRITZ!Box call notification with the WhatsApp caller's details; `time` is when the event happened (for `ended`, when the call ended); `direction` is `incoming` or `outgoing`; `caller` is what Call history shows (the name from your caller lists, else the phone number); `number` is the phone number with `+` (empty if WhatsApp did not give one) and `name` the name from your caller lists (empty if none); `line` is the WhatsApp account's name in Ringmeow; `result` (`ended` only) is as shown in Call history (for example `Answered`, `Not answered` or `Blocked`); `duration` is how many seconds the call lasted once answered (0 if it was not, and in `ringing` and `answered`). **Save and send a test event** sends a pretend call with `"test": true`.

- Addresses must use `http://` or `https://` and be on your home network: a private IP address, or a name that points only to private IP addresses (checked again when connecting). Ringmeow can only check that an address is private, not which device answers there, so enter only addresses of your own devices; if the computer is also connected to another private network, such as a VPN, check the addresses are on your home network. `localhost` is refused; to reach a program on the Ringmeow computer itself, such as Home Assistant, use that computer's home-network IP address. This keeps call details inside your home.
- Ringmeow waits at most 5 seconds, does not follow redirects and treats any answer other than 2xx as a failure. It tries twice more, after 5 and 30 seconds, then writes a line in the Log. Calls never wait for the webhook: events are sent one at a time, in order, in the background, so a slow device can make later events arrive late. If devices stay unreachable and 50 events are waiting to be sent, newer events are skipped and the Log says how many. An event is only sent to the addresses saved when it happened; if you remove an address or turn the webhook off, events still waiting and their retries stop, and unticking an event stops waiting events of that kind for good, even if you tick it again before they would have been sent.
- Leave the box empty to turn the webhook off. The addresses are stored in the encrypted settings database and included in encrypted backups; treat them like passwords, because anyone who knows one can send events to it. A restored backup keeps them: after restoring onto a different computer or network, check them under **Webhook for calls** and send a test event. Ringmeow 1.0.22 and earlier ignore the addresses saved when **Ended** is unticked, so a backup restored into one of those versions has the webhook turned off, with no addresses: add them again there if you need the webhook. The same applies if you install 1.0.22 or earlier over a newer version by hand, without restoring a backup: that version drops those addresses the next time it saves its settings. Automatic rollback after a failed update is not affected, because it restores the earlier data first. The Log only ever shows the device's name and port.

For Home Assistant, create an automation with a **Webhook** trigger and use `http://<home-assistant-IP>:8123/api/webhook/<webhook-id>`. To act on a new message only, add the condition `{{ trigger.json.result == "Left a voicemail" }}` with **Ended** ticked; to show how many are waiting, tick **Voicemail** and use `{{ trigger.json.new_messages }}`.

## Log

**Log** shows Ringmeow's latest messages, newest first: Ringmeow starting, WhatsApp accounts connecting and disconnecting, phones coming online, alerts and webhooks, and anything that failed. Errors are red and warnings yellow. Not every error is a real fault: many are brief and clear up by themselves.

The last 200 messages are kept in the encrypted settings database on this computer, so they survive a restart, and are left out of backups. Ringmeow's messages are written not to include passwords or codes. As a safeguard, web addresses are shortened to the device's name and port (no user name, password, path or query), and values such as `token=…`, `password="…"` or `"token": "…"` are hidden; the journal copy is cleaned the same way. This catches the common forms, not every possible one, so treat the log as private. **Clear** empties the log. The same messages also go to the system journal (`journalctl -u ringmeow`).

## System and machine power

On Debian installations, **System** shows the host name, operating system, architecture, uptime, CPU load, memory, storage, temperature and network details. **Restart Ringmeow** restarts only Ringmeow. Under **Machine power**, type `SHUTDOWN` or `RESTART` to shut down or restart the whole machine. Both end all calls; after a shutdown, someone must turn the machine back on in person. Machine power controls are not offered in Docker, other containers or WSL.

## Dashboard backup and restore

Open **Backup and restore** in the Dashboard over either HTTP or HTTPS. The backup file is encrypted in both modes. Use HTTPS over the network to encrypt the admin password and backup passphrase in transit. Download an encrypted backup using a separate passphrase of at least 12 characters. This includes linked WhatsApp sessions, admin and SIP credentials, MFA, global and per-account caller lists, call policies, the recent calls list, alert settings (including the SMTP password), HTTP access preference, and ports. The download is limited to 64 MiB. Host-specific installation settings, firewall rules, and TLS certificate files are maintained separately.

The overview reminds you to download a backup if you have never downloaded one from the Dashboard or the last one is more than 90 days old. **Backup and restore** shows the date of the last download.

To restore, choose the backup, enter its passphrase and your current admin password, and confirm replacement. Ringmeow checks the backup before scheduling a restart. Sign in with the admin password and MFA from the restored backup. Update any SIP clients and firewall rules if the restored ports differ. Ringmeow keeps the prior database and caller lists in the protected state directory for rollback. On a different installation, pair again. Dedicated SIP logins stay inactive until you pair the same WhatsApp identity.

### Factory reset

On Debian, **Factory reset** at the bottom of **Backup and restore** deletes everything in Ringmeow and goes back to the welcome screen: WhatsApp accounts, phones, passwords, caller lists, call history, voicemail messages and all settings. Download a backup first; voicemail messages are not in it. It asks for your admin password and the word `RESET`.

- Ringmeow logs its WhatsApp accounts out. If WhatsApp could not be reached, look under **Linked devices** on each mobile and log Ringmeow out there.
- The web and SIP ports go back to those Ringmeow was installed with (the Dashboard on 8443), and the firewall follows. The computer itself, the Dashboard's certificate and the update schedule stay as they are.
- Until you choose a new admin password, anyone on your home network could choose it, so do that straight away.
- You can restore a backup from the welcome screen.

## Testing and technical notes

Live PBX tests confirmed inbound ringing, two-way audio, hangup from either end, and recovery after restarting Ringmeow. A live group voice test also passed with an allowed caller starting the call. Outgoing WhatsApp voice calls are supported. Video calls are outside the current scope.

[Installer test workflows](.github/workflows) · [Historical test and dependency notes](https://github.com/Ringmeow/Ringmeow/blob/97add2d71339e47eefe6d9fd18171fd90543a7b5/README.md#upstream-api-and-license-verification)

## Thanks

Ringmeow is built on great open-source projects: [whatsmeow](https://github.com/tulir/whatsmeow) and [HyperMeow](https://github.com/polymorfa/hypermeow), [meowcaller](https://github.com/purpshell/meowcaller), [diago](https://github.com/emiago/diago) and [sipgo](https://github.com/emiago/sipgo). Thanks also to UFW, Fail2Ban and ClamAV, which help keep your Ringmeow server safe.

A big thank you to Cloudflare, whose amazing protection and features keep [www.ringmeow.com](https://www.ringmeow.com) fast and safe; to GitHub, which looks after Ringmeow's code and builds, checks and signs every release; and to the Open Source Security Foundation, the Linux Foundation and everyone in the open-source community. Open source rules! Meow! 🐾
