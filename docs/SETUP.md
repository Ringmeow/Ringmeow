# Ringmeow setup guide

This guide takes you from a new Debian installation to a registered SIP phone or softphone with a linked WhatsApp account. Ringmeow is an experimental, unofficial integration. Pair an account you own or are authorised to link.


## Windows and Windows Server with WSL 2 — experimental

Ringmeow can currently be installed inside Debian on Windows Subsystem for Linux 2 as a **test configuration only**, on Windows and Windows Server versions that support WSL 2. Testing so far has been on Windows 11; other versions and Windows Server remain untested. For version-specific installation steps, see [Microsoft's WSL installation guidance](https://learn.microsoft.com/en-us/windows/wsl/install) and [Windows Server guidance](https://learn.microsoft.com/en-us/windows/wsl/install-on-server). Installation and Dashboard access at `https://localhost:8443` have been demonstrated, but the WSL instance may stop after the Debian terminal closes. Automatic startup/recovery, Windows-to-LAN access, SIP registration and two-way audio are **not yet verified**. Keep Norton or other antivirus protection and Windows Firewall enabled, and obtain permission before using a managed workplace computer.

1. Open **Windows PowerShell as Administrator** and run `wsl --install -d Debian`. Restart Windows if prompted, then open **Debian** from the Start menu. If Debian was not installed, run the installation command again.
2. Create a Linux username and password when prompted. Inside Debian run `sudo apt update && sudo apt full-upgrade -y`.
3. Check that `ps -p 1 -o comm=` prints `systemd`. If the prerequisites are missing, install them with `sudo apt install -y curl ca-certificates`.
4. Run `bash <(curl -fsSL https://install.ringmeow.com)` **inside Debian** and select the install option. Follow the prompts for UFW, Fail2Ban and updates. Setup offers to turn UFW on, keeping SSH open; check the result with `sudo ufw status`. Do not rely on unattended Linux reboots until Windows-side automatic recovery is working.
5. On the **same Windows computer**, open `https://localhost:8443` and follow the Dashboard setup. The private WSL IP address displayed by the installer may not be reachable directly from Windows or LAN devices; localhost working does not establish SIP connectivity.
6. For troubleshooting, run `hostname -I`, `sudo ss -lntp | grep 8443` and `sudo ufw status` inside Debian. In **PowerShell**, run `Test-NetConnection <WSL-IP> -Port 8443` using the actual Debian IP address from `hostname -I`. To restart the distribution in Windows PowerShell, use `wsl --terminate Debian` followed by `wsl -d Debian`. A Linux `sudo reboot` required manually reopening Debian during testing.

See the [Windows WSL overview and networking notes](../README.md#windows-and-windows-server-using-wsl-2-experimental--still-in-testing). **Do not assume that SIP devices can connect or that Ringmeow will continue running when Debian closes.**

## 1. Install Ringmeow

Use a 64-bit Debian PC, VM, Proxmox container, or Raspberry Pi running 64-bit Raspberry Pi OS. Your SIP device needs a network route to the Ringmeow server, and the server needs internet access.

Before installing Ringmeow, update the operating system (review planned changes first on existing or shared hosts):

```sh
sudo apt update && sudo apt full-upgrade -y
```

Reboot if required. Install the download prerequisites only if missing:

```sh
sudo apt install -y curl ca-certificates
```

If you are logged in as root, omit `sudo`. Launch the setup script from Bash.

```bash
bash <(curl -fsSL https://install.ringmeow.com)
```

Manual packages and verification files are available at [download.ringmeow.com](https://download.ringmeow.com). The public project is at [github.ringmeow.com](https://github.ringmeow.com).

Select **Install, upgrade or repair**. Back up your installation before upgrading.

On a new install, setup then offers **Express setup** (upgrades and repairs skip it and only ask about anything not yet set up): press Enter and it gives every recommended answer in one go. It shows first what it installs (Ringmeow, UFW, Fail2Ban, unattended-upgrades and, where the computer has a start-up screen, Plymouth) and what it sets up: the firewall turned on with the Dashboard and SSH reachable, Fail2Ban for Dashboard logins, automatic security updates without automatic reboots, the name `ringmeow` for a computer that still has its factory name, and the Ringmeow start-up logo. Anything already set up is kept, and antivirus is not included (main menu option 11). Type `n` to answer each question yourself.

On a Raspberry Pi, a Debian PC or a virtual machine, interactive setup shows the Ringmeow logo while the computer starts (not in containers, WSL or on Proxmox hosts). Main menu option 12 (Start-up logo) turns it off or on again; once off, it stays off. Each install, upgrade or repair puts back anything a system upgrade reset, and updates the logo if setup has a new one. Uninstall removes it and restores the start-up settings from before.

**Upgrading Debian 12 to Debian 13 (advanced):** main menu option 13 upgrades the computer to Debian 13 following Debian's own steps. Make a backup first (main menu option 2, or **Backup and restore** in the Dashboard) and copy it to another computer. The option checks the computer, then asks you to type `UPGRADE`; it runs by itself, so you can close the window and choose option 13 again to see how it is going. Calls may not work while it runs (about 20 to 60 minutes) and during the restart, and automatic updates wait until the check after the restart has run (if the new package sources, the downloads or the planned upgrade turn out not to work before anything from Debian 13 is installed, it puts the Debian 12 package sources back and updates go on again; if it stops for any other reason after switching them, such as a power cut, updates stay paused until you choose option 13 again and it has finished). After the restart it checks that Ringmeow, the firewall, Fail2Ban, SSH and automatic updates are running again and tidies up after itself, keeping only `/var/log/ringmeow-os-upgrade.log`. If something it checks is not running, option 13 checks again once you have fixed it. If it stops, option 13 carries on from where it stopped. On Raspberry Pi OS, which doesn't support upgrading in place, it explains the route instead: back up, write the latest Raspberry Pi OS to a new card, install Ringmeow and choose **Restore from backup**.

Interactive setup also adds a **nightly check** (a small timer at about 05:15, after the night-time updates). Each night it puts back the start-up logo if an update reset it, and checks that what setup switched on is still on: the firewall, Fail2Ban, automatic security updates and the Ringmeow service. It never changes those itself; main menu option 5 (health diagnostics) shows "everything is purrrrfect" or what needs attention and how to fix it. Uninstall removes the nightly check, leaving nothing of setup's own files behind.

Use a computer just for Ringmeow: it becomes your home phone system (a PBX server) that runs all the time. A Raspberry Pi, a spare PC, or a virtual machine or container used only for Ringmeow is ideal. New installations ask you to confirm this first.

**Network and IP address (main menu option 7):** shows this computer's IP address, whether it is automatic (DHCP) or static, the router, the DNS servers and the Dashboard address. On systems that use NetworkManager (such as Raspberry Pi OS), it can also make the current IP address static, change to a different IP address, or go back to automatic. Every change switches back by itself after about 2 minutes unless you keep it, so an SSH connection that drops always comes back. After changing to a different IP address, open the Dashboard at the new address, save your SIP network settings again in **Phones**, and change the Server on every phone. In containers, WSL and without NetworkManager it only shows the details; reserve the IP address in your router instead.

UFW is a Linux firewall. Setup offers to install it and turn it on (Yes by default). Before turning it on, setup finds your SSH ports and allows them from any IP address, like the Dashboard, with repeated attempts slowed down; you can restrict SSH further yourself. Ringmeow configures access to the Dashboard and opens the SIP and audio ports for the SIP devices you approve. You can turn UFW on later from main menu option 8 (Check firewall). If the computer still has its factory name, such as `raspberrypi`, setup also offers to rename it to `ringmeow`. For full control, install `Ringmeow.deb` yourself instead: it installs Ringmeow only. If you manage the firewall yourself, ensure the configured Dashboard port, SIP port, and UDP ports 17000–17127 (17000–17015 before version 2.1.0) are reachable from the appropriate devices.

## 2. Open the Dashboard

Open the address shown at the end of setup from your browser. For example, if the Ringmeow server is at `192.168.50.10`, the default address is:

```text
https://192.168.50.10:8443/
```

HTTP is also available on the default port 8443. Under **Connection and ports**, selecting 80 or 443 also enables the other standard web port if available. The selected port continues working if the other is busy. Custom ports share HTTP and HTTPS. **Allow HTTP access** is on by default on Debian; to disable it, sign in over HTTPS first. Use HTTPS on a trusted network and verify the server certificate if prompted.

Keep the unconfigured Dashboard off the internet. The first visitor to finish setup controls the installation. Select **New installation** and create a unique admin password of 12 to 128 characters. No setup code is required. Sign in to start the guide. Set up two-step verification and save your recovery codes, review the server IP address and ports, choose which phones may connect and pair WhatsApp. Save each change before selecting **Next**. After sign-in, **Skip for now** advances without saving and **Go to Dashboard** leaves the guide. Leaving the pairing step cancels a pending scan started there. Choose **Finish** to see the Dashboard. To return later, including after a change of browser or server IP address, choose **Help → Open setup guide**. Finish or dismiss the reminder to hide it permanently. Use **Show SIP password** to record a new SIP login before saving. Existing SIP passwords cannot be recovered. Existing installations do not start the guide automatically. To migrate instead, choose **Restore from backup**, submit the encrypted file and passphrase and sign in after restart with the restored password and MFA. You will use this password for Dashboard sign-in and for administrator-only settings changes. For safety, the Dashboard signs you out after 30 minutes without use, or 8 hours after signing in; signing in again takes you back to where you were.

## 3. Add a SIP device

Open **Set up a SIP device** in the Ringmeow Dashboard and choose which phones may connect.

**Any phone on my home network** (recommended):

1. Select **Any phone on my home network**. The Dashboard shows the network, for example `192.168.50.0/24`.
2. Enter the current admin password, save, and allow Ringmeow to restart.
3. Enter the server, port, username and SIP password on each phone (see section 6). Ringmeow learns each phone's IP address when it logs in, so you never need to find it, and a phone keeps working if your router gives it a new IP address.

Phones still need a valid SIP username and password, and devices outside your home network are refused. Give each phone its own SIP login under the linked account's **SIP settings**. Phones that share one login take turns as that line's phone.

**Only these IP addresses** (stricter). Use this for a PBX or FRITZ!Box with a fixed IP address, a VPN, or a network shared with people you do not trust:

1. Find the IP address of your home phone, PBX, or softphone. On a Yealink phone, its IP address is shown in the phone's status screen. Reserve it in your router so it stays the same.
2. Select **Only these IP addresses** and enter the IP address of your primary SIP device.
3. If you have more devices, enter the other IP addresses under **Additional SIP device IP addresses**, separating them with commas. For example, `192.168.50.21, 192.168.50.22`.
4. Enter the current admin password, save, and allow Ringmeow to restart.

For a VPN connection, enter the source IP address Ringmeow sees for the SIP device. The local Wi-Fi IP may differ. If your browser and softphone run on the same device using the same route, the Dashboard shows the browser's connection address as a hint.

**Add a phone without its IP address.** With **Only these IP addresses**, select **Add a phone**, then enter the details from **Phone settings** on the new phone within 10 minutes. Ringmeow accepts a login from anywhere on your home network during those 10 minutes, saves the first phone that logs in with a correct password, and closes again. The Dashboard shows the phone it found. Select **Stop waiting** to close early. With **Any phone on my home network** there is nothing to add, so the button is not shown.

Ringmeow displays its SIP server IP address and port in the registration card. This is the IP address your SIP phone connects to.

To tell your devices apart, select **✎ Rename** under a phone in **Phones → Your phones**, enter a name such as `Kitchen phone`, and save. Names are private Dashboard labels, are saved in encrypted backups, and do not change which devices are approved.

## 4. Link your WhatsApp account

1. In the Dashboard, open **WhatsApp accounts** and choose **Pair WhatsApp**.
2. In WhatsApp on your mobile, open **Linked devices** and select **Link a device**.
3. Scan the QR code shown in the Dashboard and wait for **Connected**.

You can add more WhatsApp accounts using **Add WhatsApp account**.

A linked WhatsApp account can be given a friendly name with **✎ Rename** under the account in **WhatsApp accounts**. Names are private dashboard labels, saved in encrypted backups, and do not affect credentials or the WhatsApp profile.

## 5. Choose SIP credentials

Choose one of these options.

- **Shared line** — disabled by default on fresh installations. Enable it under **Phones** before registering a shared phone. Then under **Passwords → SIP credentials**, set a SIP username and password. The shared line uses the primary SIP device IP address from step 3.
- **Dedicated line** — under the linked WhatsApp account, open **SIP settings**. Choose the SIP device IP address, enter a unique SIP username and password, and save the dedicated credentials using your admin password.

- **More phones** — under **Phones**, choose **Add another phone** to give each phone its own extension and SIP password. Then tick it under **WhatsApp accounts → Phones that ring** for every account that should ring on it.

Use the matching SIP credentials on your phone. Dedicated SIP credentials allow each linked WhatsApp account to have its own registration and route.

The **Phones** page also lets you disable the shared SIP extension. Dedicated SIP accounts keep working; re-enable the shared line and register it again if needed.

## 6. Configure a desk phone or softphone

New Debian installations use standard SIP over UDP and RTP by default. For a first test, use the following settings. Replace the example values with the server IP address, port, and credentials shown in your own Dashboard.

| SIP phone setting | Example or value |
| --- | --- |
| Account or label | Ringmeow |
| SIP server / registrar / domain | `192.168.50.10` |
| SIP port | `5060` (or the configured port) |
| SIP username | Your shared or dedicated SIP username |
| Authentication / register name | The same SIP username |
| SIP password | The matching SIP password |
| Transport | UDP |
| Audio codecs | G.711 A-law (PCMA), G.711 μ-law (PCMU) |
| RTP encryption (SRTP) | Disabled when using UDP |
| Outbound proxy | Disabled for a direct connection |
| STUN / NAT traversal | Disabled for a direct routed connection |

### FRITZ!Box (with DECT, analogue or IP handsets)

Use the FRITZ!Box's own LAN IP as the SIP device IP address in Ringmeow. FRITZ!Box registers as the SIP client and routes calls to its assigned handsets.

1. Open the FRITZ!Box web interface, then **Telephony → Telephone Numbers** (sometimes called **Own Numbers**).
2. Select **New Telephone Number**, then choose **Other provider**.
3. In the telephone number and user name fields, enter the Ringmeow SIP username. If an authentication name is offered, use the same username. Enter the matching SIP password.
   Keep the Ringmeow SIP username as it is (digits only, the same in Ringmeow and on the FRITZ!Box). If you also set up an IP phone on the FRITZ!Box itself, under **Telephony → Telephony Devices**, give that phone a login with at least one letter in it, so it can never be the same as the number of someone who calls you. If an IP phone's login on the FRITZ!Box matches a caller's number, the box can turn that caller's incoming calls away with **401 Unauthorized** while other callers get through (seen with FRITZ!OS 8.51).
4. Enter the Ringmeow server IP as the registrar. Use the configured SIP port in the port field if offered. On firmware that does not accept a custom registrar port, configure Ringmeow to use UDP port 5060 if that port is available.
5. Leave external proxy and STUN settings empty for a direct LAN route. Use ordinary unencrypted telephony (UDP/RTP) for the first test.
6. Save and confirm successful registration. Under **Telephony → Telephony Devices**, assign the new number to one handset for incoming calls. Select it for outgoing calls when testing the Ringmeow route. Keep your usual outgoing telephone number available for regular and emergency calls.

FRITZ!OS names and available fields vary by model and firmware. See the [FRITZ!Box telephone number setup guide](https://uk.fritz.com/service/knowledge-base/dok/FRITZ-Box-5690-Pro/32_Configuring-internet-telephone-numbers-in-FRITZ-Box/).

### Yealink T33P and similar desk phones

Open the phone's web interface and select **Account → Register**. Enable the line and enter the register name, user name, password, SIP server and port. Select UDP as the transport. Choose PCMA and PCMU under **Account → Codec → Audio Codec**, and verify that SRTP is disabled under **Account → Advanced** for a UDP installation. [Yealink codec guide](https://support.yealink.com/docs/sip-t33p-g/audio-codecs/8cd0dd47b7e840f0a23a505fb94b7912).

### Other SIP devices

Use the same settings table for any manually configurable SIP endpoint. Menu names vary by model and firmware. Registration, codecs, audio and call handling need to be verified with each device.

| Device or platform | Where to start |
| --- | --- |
| Grandstream GXP / GRP / WP / HT | Open the account or FXS port configuration. Set SIP server, SIP User ID, Authenticate ID (same as user ID), password, transport and preferred codecs. [Grandstream GRP guide](https://documentation.grandstream.com/knowledge-base/grp260x-series-administration-guide/) |
| Snom desk phones | Configure an SIP identity with the account, registrar, authentication user and password. Enable PCMA or PCMU. [Snom user guide](https://service.snom.com/download/attachments/234332150/UM_D812_en_Rev-1.pdf?api=v2) |
| Cisco / Poly / other SIP desk phones | Use a line or service-provider account with a matching registrar and authentication name. Use SIP-capable firmware that allows third-party registration. |
| Asterisk / FreePBX and other SIP PBXs | Configure an authenticated SIP trunk with outbound registration to Ringmeow. Approve the PBX IP and route incoming calls to a test extension or ring group. Configure an explicit outgoing route to the Ringmeow trunk. [Asterisk SIP registration guide](https://docs.asterisk.org/Configuration/Channel-Drivers/SIP/Configuring-res_pjsip/Configuring-Outbound-Registrations/) |
| Linphone / MicroSIP / other softphones | Add an existing SIP account with the registrar IP address, port, username and password. Match transport and G.711 codecs. |

### Zoiper and other softphones

Add a SIP account with the same credentials. If automatic configuration fails, enter the server IP address with the configured port manually, select UDP transport, and enable PCMA and PCMU in the account's advanced audio settings. Check that the microphone and speaker are selected and working.

For TLS, first select TLS in the Ringmeow Dashboard under **Connection and ports**, configure the SIP device for TLS and SRTP, and configure trust for the SIP server certificate. TLS uses SHA-256 Digest, while Debian UDP uses MD5 Digest by default for legacy SIP device compatibility.

Save the account and wait for the phone to show **Online** on the Ringmeow Dashboard. Then press **Ring my phones** to check that it rings; the call shows **Ringmeow test** and stops after 20 seconds. Answer it to hear a cat meow: if you hear it, sound from Ringmeow reaches your phone. Open **Phone settings** under a phone to see and copy the exact server, port and username to enter.

## 7. Allow incoming calls

Open **Call forwarding**. Select **Allow listed callers only** and add a caller's full international phone number, or choose **Allow all calls except blocked callers**. With voicemail on, tick **Send everyone else to voicemail** to let callers who are not listed leave a message. The global block list takes priority for every account. Under **WhatsApp accounts → Account caller rules**, accounts inherit the global policy by default, can use their own allow list, or can allow all except blocked callers. Account block lists apply in every mode. Check that Do Not Disturb permits the test call.

Call the linked WhatsApp number from another authorised WhatsApp account. Your SIP phone should ring. Answer it, speak from both ends, and hang up. Also test answering on the mobile and check that the other device stops ringing.

## 8. Enable outgoing WhatsApp calls

Outgoing calling is enabled by default on new installations. Restores and upgrades preserve saved preferences.

1. Open **Outgoing WhatsApp calls** in the Dashboard.
2. Review outgoing calling, choose your dialling country, and save using the current admin password.
3. Dial a full national or international number using your registered Ringmeow SIP account. International numbers start with `+` or `00`. For a UK national number, use the normal leading `0`.

A phone calls out from the WhatsApp account that rings on it. If several accounts ring on it, choose which one it calls from under **Outgoing calls**.

To ring another phone in your home, dial its extension; dial **200** to ring them all. On a phone behind a FRITZ!Box, first add a dialling rule there: **Telephony → Call Handling → Dialling Rules → New Dialling Rule**, for numbers that start with `20`, and choose the Ringmeow telephone number to call with. Then 200 to 209 go to Ringmeow, and all your other calls go out as before. Do not make a rule for `1`: numbers such as 101, 112 and 999 must stay with your telephone company. See [Extensions](../README.md#extensions-calls-between-your-phones).

Test both audio directions. Use your normal telephone service for emergency calls.

## 9. Updates and troubleshooting

Under **Software updates**, select **Check for updates**, then **Install update** when a new version is available. Clean Debian installations enable verified automatic updates by default at 03:00 server local time. You can change the time or turn automatic updates off. Existing schedules and opt-outs are preserved on upgrade. Automatic and dashboard-requested installs wait for ringing or active bridged calls to finish. After **Install update** or **Verify and install**, the Dashboard shows **Updating Ringmeow** and reloads by itself when Ringmeow is back; sign in again if asked. The overview then shows **What's new** until you choose **Got it**. Back up important settings and linked sessions in the Dashboard's **Backup and restore** section.

| Symptom | Check |
| --- | --- |
| Dashboard cannot open | Confirm the server IP, Dashboard port, network route and firewall. |
| Forgot the admin password | Select **Forgot your password?** on the sign-in page, then **Get a code**, and follow the page: the code comes by e-mail if the e-mail settings under **Alerts** are filled in, and the page shows the command that reads it on the server. The code works once, for 15 minutes. |
| Dashboard stopped opening after wrong passwords | Fail2Ban login protection (if you turned it on in setup) blocks a device for 15 minutes after five wrong Dashboard passwords within ten minutes. Ringmeow keeps running and calls still ring your phones. Fail2Ban blocks the address the server sees, so only that device is blocked on a home network, but devices that reach the server through the same address (for example over a VPN or from outside your home) are blocked together. A block covers all TCP connections from that address, including SSH (a phone app there that uses SIP over TCP or TLS is blocked too; SIP over UDP is not). Wait 15 minutes, or use the server's own keyboard, or a device the server sees with a different address, and run `sudo fail2ban-client set ringmeow-dashboard unbanip <device IP>`. See blocked devices with `sudo fail2ban-client status ringmeow-dashboard`. |
| Waiting for registration | Confirm the SIP credentials, server port, transport, and approved SIP device IP. |
| VPN registration fails | Use the source IP Ringmeow receives through the VPN. |
| One caller never gets through (FRITZ!Box) | If the box answers only that caller with 401 Unauthorized, or their calls go to your mobile or voicemail instead, check whether the login of an IP phone set up on the FRITZ!Box (**Telephony → Telephony Devices**) is the same as that caller's number. Change that login to one with a letter in it, and update the same login on that phone or app. Leave Ringmeow's SIP username, your provider's details and the firewall unchanged. |
| SIP 484 | Use a complete number in the selected dialling country or a valid international number. |
| SIP 488 | Confirm PCMA or PCMU, matching RTP/SRTP security settings, and the device's reachable media IP address. |
| Call rings but audio fails | Press **Ring my phones** and answer: if you hear the tone, sound from Ringmeow reaches the phone. Check the microphone, speaker, codec selection, VPN route and RTP firewall rules. |
| A call did not ring | Look at **Call history** on the overview, or open **Call history** in the menu for the full list. It shows whether the call was blocked, silenced by Do Not Disturb, arrived while no phone was online, or found the line busy. Each call is marked **Incoming** or **Outgoing**, with the line (WhatsApp account) it used; calls made from your home phones show the number dialled and whether it was answered. |
| Red disconnect warning | Open **WhatsApp accounts**. If the link was removed on the phone or WhatsApp ended it, pair the same number again. A number on the shared line works again straight away. A number with its own SIP login gets it back if you pair within 30 days, have not given that login to another number and have not removed the account; otherwise, set up a new login. If the link was not removed, check the internet connection; Ringmeow keeps reconnecting. |
| Test e-mail fails | Check that **E-mail provider** matches your account, the username, and that the password is an app password if your provider wants one (the provider's tip says). With **Other**, check the SMTP server, port and connection type (TLS or STARTTLS). Outlook.com and Hotmail addresses cannot be used. |
| Alert test does not ring | Register a SIP phone for a linked account and check that Do Not Disturb is off. |
| Something went wrong | Open **Log** for Ringmeow's latest messages: errors are red and warnings yellow. Many errors are brief and clear up by themselves. |
| Webhook test fails | Check the address and port, that the device is switched on, and that the address is on your home network. |

If a call fails, report the installed Ringmeow version, SIP device model, whether you are using a LAN or VPN, the call direction, SIP error code, and which side can hear the other. Keep passwords and authentication data private.

## 10. Alerts (optional)

Ringmeow can e-mail you about missed and blocked calls, send a daily or weekly call list, tell you when a phone goes offline or an update is installed, and ring your phones or e-mail you when a WhatsApp account disconnects.

1. Open **Alerts**.
2. Under **E-mail settings**, choose your **E-mail provider** and follow its tip for the username and password; many providers want an app password, and the tip links to the provider's page for making one. Choose **Other** to type the SMTP details yourself. Enter the address to send e-mails to and the sender address.
3. Tick what you would like under **Call history**, **Phones and updates** and **WhatsApp disconnected**, and choose the times for the call lists.
4. Enter your current admin password and select **Save alerts**.
5. Press **Send a test** under an option to get an example of that e-mail, marked [Test]. **Ring a test** under **Ring my phones** rings them. **Save and test** at the bottom sends a plain test e-mail and rings your phones if **Ring my phones** is ticked.

A WhatsApp disconnection sends at most one ring and one e-mail, plus a second e-mail when the account connects again. See [Alerts](../README.md#alerts) for details.

**Backup by e-mail:** under **Backup by e-mail**, tick **E-mail me an encrypted backup**, choose every week or every month and a backup password of at least 12 characters, and save. Keep that password somewhere safe, away from this computer: a backup cannot be opened without it.

**Voicemail:** open **Voicemail**, tick **Take a message when nobody answers** and save. Callers who are not on your allow list reach it only if you tick **Send everyone else to voicemail** under **Call forwarding**. Callers hear a ready-made greeting; to use your own, choose a recording under **Greeting** and select **Save greeting**. With more than one WhatsApp account, you can give each its own. Tick **E-mail me each message as a sound file** to get messages by e-mail, with the e-mail settings above. Then ask someone to call you on WhatsApp and let it ring. Dial **1571** on a home phone to listen, or use the Dashboard. Press **4** after the messages to record your greeting or change your PIN on the phone. If your mobile phone uses night mode, enter its hours under **More options**, or WhatsApp on it can end a call before voicemail answers. See [Voicemail](../README.md#voicemail) for details.

## 11. Webhook for calls (optional)

To send each call to your home automation, such as Home Assistant, ioBroker or Node-RED:

1. In your home automation, create a webhook and copy its address, for example `http://192.168.1.20:8123/api/webhook/ringmeow-calls`. Use the home-network IP address of the computer running your home automation, even if that is the Ringmeow computer itself (`localhost` and `127.0.0.1` are refused). A name such as `homeassistant.local` works only if the Ringmeow computer can look it up.
2. In the Dashboard, open **Webhook for calls** and paste the address (up to 3, one per line). Addresses must be on your home network. Tick the call events to send: **Ringing**, **Answered** and **Ended** (only **Ended** is ticked unless you choose otherwise).
3. Enter your current admin password and select **Save and send a test event**.
4. Check that your home automation received a pretend call marked `"test": true`.

After that, each chosen event is sent (best effort) as JSON with the event, a call ID that is the same in every event for one call, the time, direction, number and name, and line; **Ended** adds the result and how many seconds the call lasted. See [Webhook for calls](../README.md#webhook-for-calls) for details.

## 12. System information and machine power

**System** shows the machine's details, such as uptime, memory, storage and temperature. On Debian installations, **Machine power** can restart or shut down the whole machine: type `RESTART` or `SHUTDOWN` to confirm. This ends all calls. After a shutdown, the machine must be turned on again in person.

[Return to the Ringmeow README](../README.md) · [Report an issue](https://github.com/Ringmeow/Ringmeow/issues)

### Docker installations (advanced)

On a Docker host with the managed Ringmeow firewall helper installed, the **Phones** page also accepts additional private IPv4 addresses. Assign each additional device its own dedicated SIP login under **WhatsApp accounts → SIP settings**. The host's SIP listening IP stays fixed; device settings and approved firewall peers are restored from the encrypted backup.

This feature requires the matching host-side helper (`installers/docker/firewall.py`) and its restricted Unix socket, exposed to the unprivileged container. Enable `RINGMEOW_SIP_FIREWALL_DEVICES=1` only after upgrading that helper. A Docker installation without the helper continues to use its host-managed approved IP and firewall configuration. Do not expose SIP or the helper socket publicly.

## Signed offline updates

Each release includes ready-made upgrade files for the most recent earlier versions. On the [latest release](https://github.com/Ringmeow/Ringmeow/releases/latest), open **Assets** and download `Ringmeow-INSTALLED-to-NEW.tar`, where INSTALLED is the version shown under **Software updates** or **About** (for example `Ringmeow-0.1.86-1-to-0.1.87-1.tar`). Transfer the .tar file to your Dashboard computer.

If there is no file for your installed version, use **Check for updates** while the server is online, or make the file yourself: on a connected Debian machine with GitHub CLI, GNU tar and dpkg, run `bash installers/linux/offline-archive.sh INSTALLED_VERSION NEW_VERSION` from the Ringmeow source, using exact versions including the Debian revision, without a leading v. The helper downloads and verifies both signed public releases and creates the archive.

In **Software updates**, open **Upgrade from file**, select the archive and choose **Verify and install**. The server needs no internet connection for this step. Older Dashboards with four upload fields still require the two original DEBs and both matching signature files to upgrade to this version. The service verifies provenance and installed dependencies and defers changes during calls. Unsigned builds and missing rollback versions are rejected. Keep your encrypted backup. Check results with `journalctl -u ringmeow-update.service`.

### Restoring on replacement hardware

Use your encrypted backup and its passphrase. On another installation, Ringmeow removes copied WhatsApp sessions and keeps dedicated SIP credentials inactive until you successfully pair the matching WhatsApp identity. Another account cannot activate them. Explicit account removal deletes its dedicated login. Same-installation restores retain their links.

### Recovery and updates

If a saved IP address disappears after a DHCP change, SIP pauses. Open the Dashboard on the new IP address and save the SIP network settings again.

The updater verifies the exact rollback release before fetching a newer package. Failed online attempts back off for 15, 30 and 60 minutes. After four failures, start a new check or wait for the next scheduled check. Review the service journal for details.

On service startup, Ringmeow renews marked installer-generated certificates nearing expiry. Custom certificates remain your responsibility. A separate locally verified certificate handles loopback probes if needed.
