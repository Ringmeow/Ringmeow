#!/usr/bin/env python3
"""Checks the login message only prints checked values."""
import importlib.machinery
import importlib.util
import json
import os
import tempfile
from pathlib import Path

script = str(Path(__file__).resolve().parents[2] / "installers/linux/login-message")
loader = importlib.machinery.SourceFileLoader("login_message", script)
spec = importlib.util.spec_from_loader("login_message", loader)
m = importlib.util.module_from_spec(spec)
loader.exec_module(m)


class Result:
    def __init__(self, out=""):
        self.returncode, self.stdout = 0, out


def fake(state="active", version="1.0.12-1"):
    def run(cmd, **kwargs):
        return Result(state + "\n" if cmd[0] == "systemctl" else version)
    return run


d = m.dashboard_address
assert d({"webPort": 8443, "adminMode": "https", "adminLan": "192.168.1.50"}) == "https://192.168.1.50:8443"
assert d({"webPort": 443, "adminMode": "both", "adminLan": "10.0.0.2"}) == "https://10.0.0.2"
assert d({"webPort": 80, "adminMode": "http", "adminLan": "192.168.1.5"}) == "http://192.168.1.5"
assert d({"webPort": 8080, "adminMode": "http", "adminLan": "8.8.8.8"}) == "http://localhost:8080"
assert d({"webPort": 8443, "adminLan": "\x1b]0;evil\x07"}) == "https://localhost:8443"
assert d({"webPort": "8443"}) == "" and d({"webPort": True}) == "" and d({"webPort": 70000}) == "" and d([]) == ""

with tempfile.TemporaryDirectory() as t:
    proc = Path(t, "proc")
    (proc / "4242").mkdir(parents=True)
    (proc / "4242" / "comm").write_text("ringmeow\n")
    (proc / "5151").mkdir()
    (proc / "5151" / "comm").write_text("bash\n")
    runtime = os.path.join(t, "connection.json")

    def write(pid):
        Path(runtime).write_text(json.dumps({"pid": pid, "webPort": 8443, "adminMode": "https", "adminLan": "192.168.1.50"}))

    # A live Ringmeow process wins even while systemd still says "activating".
    write(4242)
    out = m.message(runtime, fake("activating"), proc)
    assert "Ringmeow 1.0.12 is running." in out and "https://192.168.1.50:8443" in out, out
    # A stale file (process gone or reused) is ignored; systemd decides.
    for pid in (9999, 5151, "4242", 1):
        write(pid)
        assert "not running" in m.message(runtime, fake("inactive"), proc)
        assert "is starting" in m.message(runtime, fake("activating"), proc)
        assert m.message(runtime, fake("active"), proc) == "\n  Welcome to Ringmeow!\n  Ringmeow 1.0.12 is running.\n"
        for state in ("active", "inactive", "activating", "failed", ""):
            assert m.message(runtime, fake(state), proc).startswith("\n  Welcome to Ringmeow!\n  "), state
    missing = os.path.join(t, "missing")
    assert "not running" in m.message(missing, fake("failed"), proc)
    assert "not running" in m.message(missing, fake(""), proc)
    write(4242)
    assert "Ringmeow is running" in m.message(runtime, fake(version="1.0\x1b[31m"), proc)
    Path(runtime).write_text("{bad")
    assert "Open" not in m.message(runtime, fake(), proc)
print("login message: ok")
