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
             "Turn on the firewall now? (recommended) [Y/n] y"):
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
print("Express setup test passed.")
