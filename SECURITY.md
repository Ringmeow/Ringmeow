# Security policy

Ringmeow handles WhatsApp sessions, SIP passwords and call audio, so security reports are very welcome.

## Reporting a problem

Please **don't** report security problems in public issues or discussions.

Report them privately instead: open the repository's **Security** tab and choose **Report a vulnerability** (https://github.com/Ringmeow/Ringmeow/security/advisories/new). Only the maintainers can see the report.

If that form isn't available, email **support@ringmeow.com** with "Security" in the subject line. Keep the first email short and leave out exploit details; we'll reply and agree a private way to share them.

Please include:
- what the problem is and what someone could do with it,
- the Ringmeow version (shown on the Dashboard's About page) and your system (Raspberry Pi OS, Debian or Docker),
- steps to reproduce it, if you can.

Leave out real phone numbers, passwords, pairing codes and other personal data.

You should get a reply within a week. Once a fix is released, the advisory is published and you're credited, unless you'd rather not be.

## Supported versions

Fixes go into the latest release only. Ringmeow updates itself automatically if you leave automatic updates on, or you can choose **Install update** on the Dashboard.

## Scope

In scope: the Ringmeow app, its Dashboard, the updater and release signing, the setup script at install.ringmeow.com, and the Docker image.

Out of scope: WhatsApp itself, and the libraries Ringmeow uses (please report those to their projects; we update them regularly). The website www.ringmeow.com can be reported the same way.
