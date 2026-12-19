#!/usr/bin/python3
"""Tests turning on UFW from install.sh (main menu option 8) on a disposable
machine: saying no changes nothing; saying yes first allows SSH from anywhere
(rate-limited, like the Dashboard), then turns UFW on.
Run as root with UFW installed and off."""
import os
import pty
import select
import shutil
import subprocess
import tempfile
import time

SESSION = "203.0.113.5 50000 10.1.0.4 2222"  # an SSH session on port 2222


def ufw(*args):
    return subprocess.run(["ufw", *args], env={"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C"},
                          check=True, stdout=subprocess.PIPE, text=True).stdout


def menu_session(steps, path=None):
    """Runs the menu; steps is a list of (text to wait for, reply). Each text
    is looked for only after the previous one."""
    master, slave = pty.openpty()
    env = dict(os.environ, SSH_CONNECTION=SESSION, LC_ALL="C")
    if path:
        env["PATH"] = path + ":" + env.get("PATH", "/usr/sbin:/usr/bin:/sbin:/bin")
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
assert "You can restrict SSH further yourself." in out, out
assert "The firewall stays off." in out, out
assert ufw("status").startswith("Status: inactive")
assert "Ringmeow (SSH)" not in ufw("show", "added")

# If UFW cannot be turned on, the SSH rules setup added are taken away again.
fake = tempfile.mkdtemp()
with open(os.path.join(fake, "ufw"), "w") as f:
    f.write('#!/bin/sh\nfor a in "$@"; do [ "$a" = enable ] && exit 1; done\nexec /usr/sbin/ufw "$@"\n')
os.chmod(os.path.join(fake, "ufw"), 0o755)
out = menu_session([(b"Choose an option:", b"8\n"), (b"Turn on the firewall now?", b"\n"),
                    (b"Choose an option:", b"0\n")], path=fake)
assert "The firewall could not be turned on here" in out, out
assert "Nothing else was changed." in out, out
assert ufw("status").startswith("Status: inactive")
assert "Ringmeow (SSH)" not in ufw("show", "added"), ufw("show", "added")

# A port that already had a rule (here with the user's own comment) keeps it
# when setup has to back out.
subprocess.run(["ufw", "limit", "2222/tcp", "comment", "my own SSH rule"], check=True, stdout=subprocess.DEVNULL)
out = menu_session([(b"Choose an option:", b"8\n"), (b"Turn on the firewall now?", b"\n"),
                    (b"Choose an option:", b"0\n")], path=fake)
assert "already has a firewall rule of your own, so setup leaves it as it is" in out, out
assert "ufw limit 2222/tcp comment 'my own SSH rule'" in ufw("show", "added").splitlines(), ufw("show", "added")
subprocess.run(["ufw", "delete", "limit", "2222/tcp"], check=True, stdout=subprocess.DEVNULL)
assert "2222/tcp" not in ufw("show", "added")
shutil.rmtree(fake)

# Saying yes (the default) allows SSH, then turns the firewall on.
out = menu_session([(b"Choose an option:", b"8\n"), (b"Turn on the firewall now?", b"\n"),
                    (b"Choose an option:", b"0\n")])
assert "The firewall is on." in out, out
status = ufw("status")
print(status)
assert status.startswith("Status: active"), status
added = ufw("show", "added")
print(added)
rule = "ufw limit 2222/tcp comment 'Ringmeow (SSH)'"
assert rule in added.splitlines(), (rule, added)
assert "SSH is allowed on port " in out, out
# Every SSH rule is a rate-limited rule for a port, open to any address.
ssh_rules = [line for line in added.splitlines() if "Ringmeow (SSH)" in line]
assert ssh_rules and all(line.startswith("ufw limit ") and "/tcp comment" in line and " from " not in line
                         for line in ssh_rules), added

# Once the firewall is on, the menu does not ask again.
out = menu_session([(b"Choose an option:", b"8\n"), (b"Choose an option:", b"0\n")])
assert "Turn on the firewall now?" not in out, out
print("SSH firewall test passed.")
