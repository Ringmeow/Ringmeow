#!/usr/bin/python3
"""Tests Express setup on a disposable machine: main menu option 1, then
Enter at the Express question, installs Ringmeow from the latest release and
gives every recommended answer by itself. Run as root with UFW installed and
off, and a factory computer name (debian)."""
import os
import re
import pty
import select
import subprocess
import time


def run(*args):
    return subprocess.run(args, check=False, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
                          env={"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C"}).stdout


master, slave = pty.openpty()
env = dict(os.environ, SSH_CONNECTION="203.0.113.5 50000 10.1.0.4 22", LC_ALL="C")
process = subprocess.Popen(["sh", "install.sh"], stdin=slave, stdout=slave, stderr=slave, env=env)
os.close(slave)
output, position = b"", 0
steps = [(b"Choose an option:", b"1\n"), (b"Use Express setup?", b"\n")]
try:
    for wanted, reply in steps:
        deadline = time.monotonic() + 120
        while wanted not in output[position:]:
            remaining = deadline - time.monotonic()
            assert remaining > 0 and select.select([master], [], [], remaining)[0], (wanted, output.decode(errors="replace"))
            output += os.read(master, 4096)
        position = output.index(wanted, position) + len(wanted)
        os.write(master, reply)
    deadline = time.monotonic() + 1200
    while process.poll() is None and time.monotonic() < deadline:
        if select.select([master], [], [], 1)[0]:
            try:
                output += os.read(master, 65536)
            except OSError:
                break
    assert process.wait(timeout=60) == 0
finally:
    if process.poll() is None:
        process.kill()
        process.wait()
    os.close(master)
out = output.decode(errors="replace")
print(out)

# Express answered every question with the recommended answer.
for line in ("Is this computer just for Ringmeow? [Y/n] y",
             "Enable this protection for direct Dashboard connections? [y/N] y",
             "Enable automatic OS security updates and APT cleanup? [y/N] y",
             "Rename this computer to ringmeow? (recommended) [Y/n] y",
             "Turn on the firewall now? (recommended) [Y/n] y",
             "Show the Ringmeow logo when this computer starts? (recommended) [Y/n] y"):
    assert line in out, line
assert "Adding the Ringmeow start-up logo" in out, out
assert "The firewall is on." in out, out

# And the computer is set up that way.
assert run("systemctl", "is-active", "ringmeow.service").strip() == "active"
assert run("ufw", "status").startswith("Status: active")
assert "Ringmeow (SSH)" in run("ufw", "status")
assert "Currently banned" in run("fail2ban-client", "status", "ringmeow-dashboard")
policy = open("/etc/apt/apt.conf.d/52ringmeow-os-maintenance").read()
assert 'Unattended-Upgrade::Automatic-Reboot "false";' in policy, policy
assert run("hostname").strip() == "ringmeow"
assert os.path.exists("/var/lib/ringmeow-boot-logo/on")
version = re.search(r"^setup_version=(\S+)$", open("install.sh").read(), re.M).group(1)
assert open("/var/lib/ringmeow-setup/version").read().split()[0] == version

# The nightly check is in place, and tonight everything would be purrrrfect.
assert "Every night Ringmeow checks that everything is still purrrrfect" in out, out
assert run("systemctl", "is-enabled", "ringmeow-nightly-check.timer").strip() == "enabled"
expected = open("/var/lib/ringmeow-setup/expected").read()
for item in ("firewall=on", "fail2ban=on", "updates=on", "service=on"):
    assert item in expected, expected


def nightly():
    subprocess.run(["systemctl", "start", "ringmeow-nightly-check.service"], check=True)
    return open("/var/lib/ringmeow-setup/nightly").read()


report = nightly()
assert "result=purrfect" in report, report

# It notices a firewall that was turned off, and leaves it to the owner.
run("ufw", "disable")
report = nightly()
assert "result=attention" in report and "The firewall (UFW) is off" in report, report
assert run("ufw", "status").startswith("Status: inactive")


def menu(*choices):
    """Runs the main menu in a terminal with these answers; returns its output."""
    master, slave = pty.openpty()
    proc = subprocess.Popen(["sh", "install.sh"], stdin=slave, stdout=slave, stderr=slave, env=env)
    os.close(slave)
    text, pos = b"", 0
    try:
        for choice in choices:
            deadline = time.monotonic() + 120
            while b"Choose an option" not in text[pos:]:
                assert select.select([master], [], [], max(0, deadline - time.monotonic()))[0], text.decode(errors="replace")
                text += os.read(master, 65536)
            pos = text.index(b"Choose an option", pos) + 1
            os.write(master, choice)
        proc.wait(timeout=120)
        while select.select([master], [], [], 0.5)[0]:
            try:
                text += os.read(master, 65536)
            except OSError:
                break
    finally:
        if proc.poll() is None:
            proc.kill()
        os.close(master)
    return text.decode(errors="replace")


health = menu(b"5\n", b"0\n")
assert "Nightly check (" in health and "needs your attention" in health and "firewall (UFW) is off" in health, health
run("ufw", "--force", "enable")
assert "result=purrfect" in nightly()
assert "everything is purrrrfect" in menu(b"5\n", b"0\n")

# A system upgrade that took away the start-up logo's boot setting: the
# nightly check puts it back by itself.
grub_cfg = "/etc/default/grub.d/ringmeow-boot-logo.cfg"
os.remove(grub_cfg)
run("update-grub")
report = nightly()
assert os.path.exists(grub_cfg) and "switched back on" in report and "result=purrfect" in report, report

# A repair of the installed version does not offer Express again.
master, slave = pty.openpty()
proc = subprocess.Popen(["sh", "install.sh"], stdin=slave, stdout=slave, stderr=slave, env=env)
os.close(slave)
text, pos = b"", 0
try:
    for wanted, reply in ((b"Choose an option:", b"1\n"), (b"Repair by reinstalling?", b"y\n")):
        deadline = time.monotonic() + 300
        while wanted not in text[pos:]:
            assert select.select([master], [], [], max(0, deadline - time.monotonic()))[0], text.decode(errors="replace")
            text += os.read(master, 65536)
        pos = text.index(wanted, pos) + len(wanted)
        os.write(master, reply)
    deadline = time.monotonic() + 1200
    while proc.poll() is None and time.monotonic() < deadline:
        if select.select([master], [], [], 1)[0]:
            try:
                text += os.read(master, 65536)
            except OSError:
                break
    assert proc.wait(timeout=60) == 0, text.decode(errors="replace")
finally:
    if proc.poll() is None:
        proc.kill()
    os.close(master)
repair = text.decode(errors="replace")
assert "package installation completed" in repair and "Express setup" not in repair, repair

# Uninstall leaves nothing of setup's own behind.
subprocess.run(["sh", "install.sh", "uninstall"], check=True, stdin=subprocess.DEVNULL)
for path in ("/usr/local/lib/ringmeow-setup", "/var/lib/ringmeow-setup", "/var/lib/ringmeow-boot-logo",
             "/etc/systemd/system/ringmeow-nightly-check.timer", "/etc/systemd/system/ringmeow-nightly-check.service",
             "/usr/share/plymouth/themes/ringmeow", grub_cfg):
    assert not os.path.exists(path), path
assert run("systemctl", "is-enabled", "ringmeow-nightly-check.timer").strip() != "enabled"
assert "ringmeow" not in run("systemctl", "list-timers", "--all")
print("Express setup test passed.")
