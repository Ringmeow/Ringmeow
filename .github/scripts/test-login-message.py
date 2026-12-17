#!/usr/bin/env python3
"""Checks the login message only prints checked values."""
import importlib.machinery, importlib.util, json, os, sys, tempfile
from pathlib import Path

script = str(Path(__file__).resolve().parents[2] / "installers/linux/login-message")
loader = importlib.machinery.SourceFileLoader("login_message", script); spec = importlib.util.spec_from_loader("login_message", loader); m = importlib.util.module_from_spec(spec); loader.exec_module(m)
class R:
    def __init__(s, rc=0, out=""): s.returncode, s.stdout = rc, out
def fake(active=True, ver="1.0.12-1"):
    def run(cmd, **k):
        if cmd[0] == "systemctl": return R(0 if active else 3)
        return R(0, ver)
    return run
d = m.dashboard_address
assert d({"webPort": 8443, "adminMode": "https", "adminLan": "192.168.1.50"}) == "https://192.168.1.50:8443"
assert d({"webPort": 443, "adminMode": "both", "adminLan": "10.0.0.2"}) == "https://10.0.0.2"
assert d({"webPort": 80, "adminMode": "http", "adminLan": "192.168.1.5"}) == "http://192.168.1.5"
assert d({"webPort": 8080, "adminMode": "http", "adminLan": "8.8.8.8"}) == "http://localhost:8080"
assert d({"webPort": 8443, "adminLan": "\x1b]0;evil\x07"}) == "https://localhost:8443"
assert d({"webPort": "8443"}) == "" and d({"webPort": True}) == "" and d({"webPort": 70000}) == "" and d([]) == ""
with tempfile.TemporaryDirectory() as t:
    p = os.path.join(t, "c.json"); open(p, "w").write(json.dumps({"webPort": 8443, "adminMode": "https", "adminLan": "192.168.1.50"}))
    out = m.message(p, fake())
    assert "Ringmeow 1.0.12 is running." in out and "https://192.168.1.50:8443" in out
    assert "not running" in m.message(p, fake(active=False))
    assert m.message(os.path.join(t, "missing"), fake()) == "\n  Ringmeow 1.0.12 is running.\n"
    assert "Ringmeow is running" in m.message(p, fake(ver="1.0\x1b[31m"))
    open(p, "w").write("{bad")
    assert "Open" not in m.message(p, fake())
print("login message: ok")
