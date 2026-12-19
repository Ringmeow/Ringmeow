#!/usr/bin/python3
"""Tests turning on UFW from install.sh (main menu option 8) on a disposable
machine: saying no changes nothing; saying yes first allows SSH from the home
network and from the address of the current SSH session, then turns UFW on.
Run as root with UFW installed and off."""
import os
import pty
import select
import subprocess
import time

SESSION = "203.0.113.5 50000 10.1.0.4 2222"  # an SSH session from outside the home network


def ufw(*args):
    return subprocess.run(["ufw", *args], env={"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C"},
                          check=True, stdout=subprocess.PIPE, text=True).stdout


def menu_session(steps):
    """Runs the menu; steps is a list of (text to wait for, reply). Each text
    is looked for only after the previous one."""
    master, slave = pty.openpty()
    env = dict(os.environ, SSH_CONNECTION=SESSION, LC_ALL="C")
    process = subprocess.Popen(["sh", "install.sh"], stdin=slave, stdout=slave, stderr=slave, env=env)
    os.close(slave)
    output, position = b"", 0
    try:
        for wanted, reply in steps:
            deadline = time.monotonic() + 30
            while wanted not in output[position:]:
                remaining = deadline - time.monotonic()
                assert remaining > 0 and select.select([master], [], [], remaining)[0], (wanted, output.decode(errors="replace"))
                output += os.read(master, 4096)
            position = output.index(wanted, position) + len(wanted)
            os.write(master, reply)
        deadline = time.monotonic() + 30
        while process.poll() is None and time.monotonic() < deadline:
            if select.select([master], [], [], 1)[0]:
                try:
                    output += os.read(master, 4096)
                except OSError:
                    break
        assert process.wait(timeout=30) == 0
    finally:
        if process.poll() is None:
            process.kill()
            process.wait()
        os.close(master)
    return output.decode(errors="replace")


assert ufw("status").startswith("Status: inactive")

# Saying no leaves the firewall off and adds no rule.
out = menu_session([(b"Choose an option:", b"8\n"), (b"Turn on the firewall now?", b"n\n"),
                    (b"Choose an option:", b"0\n")])
assert "SSH stays open on port " in out and "2222" in out, out
assert "You are connected from 203.0.113.5, outside your home network" in out, out
assert "The firewall stays off." in out, out
assert ufw("status").startswith("Status: inactive")
assert "Ringmeow (SSH)" not in ufw("show", "added")

# Saying yes (the default) allows SSH, then turns the firewall on.
out = menu_session([(b"Choose an option:", b"8\n"), (b"Turn on the firewall now?", b"\n"),
                    (b"Choose an option:", b"0\n")])
assert "The firewall is on." in out, out
status = ufw("status")
print(status)
assert status.startswith("Status: active"), status
added = ufw("show", "added")
print(added)
sources = ["10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "203.0.113.5"]
if "IPV6=yes" in open("/etc/default/ufw").read():
    sources += ["fe80::/10", "fc00::/7"]
for source in sources:
    rule = f"ufw limit from {source} to any port 2222 proto tcp comment 'Ringmeow (SSH)'"
    assert rule in added.splitlines(), (rule, added)
# Nothing else is opened to the whole internet.
assert "ufw limit 2222" not in added and "ufw allow 2222" not in added, added

# Once the firewall is on, the menu does not ask again.
out = menu_session([(b"Choose an option:", b"8\n"), (b"Choose an option:", b"0\n")])
assert "Turn on the firewall now?" not in out, out
print("SSH firewall test passed.")
