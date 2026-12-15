#!/usr/bin/python3
import ipaddress
import json
import os
import re
import stat
import subprocess
import sys
import time

UFW = "/usr/sbin/ufw"
RUNTIME = "/run/ringmeow/connection.json"
DASHBOARD_TAG = "Ringmeow (Dashboard)"
SIP_TAG = "Ringmeow (SIP)"
RTP_TAG = "Ringmeow (RTP media)"
# Rules added under the old WhatsSIP name are replaced by the Ringmeow ones.
MANAGED_TAGS = {DASHBOARD_TAG, SIP_TAG, RTP_TAG, "WhatsSIP (Dashboard)", "WhatsSIP (SIP)",
                "WhatsSIP (RTP media)", "WhatsSIP", "WhatsSIP managed"}
PRIVATE_NETWORKS = tuple(map(ipaddress.IPv4Network, ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")))


def ufw(*args):
    return subprocess.run(
        [UFW, *args], env={"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C"},
        stdout=subprocess.PIPE, text=True, check=True, timeout=15,
    ).stdout


def saved_rules():
    output = ufw("show", "added")
    scoped = r"^ufw (allow from \S+ to \S+ port \S+ proto (?:tcp|udp))(?: comment '([^']*)')?$"
    by_port = r"^ufw (allow \d+/tcp)(?: comment '([^']*)')?$"
    return re.findall(scoped, output, re.MULTILINE) + re.findall(by_port, output, re.MULTILINE)


def remove_saved_rules(saved):
    for command, comment in saved:
        if comment in MANAGED_TAGS:
            ufw("--force", "delete", *command.split())


def connection(pid=None):
    for _ in range(100):
        if pid is not None:
            try:
                os.kill(pid, 0)
            except ProcessLookupError:
                raise ValueError("Ringmeow exited before the SIP listener was ready.") from None
        try:
            fd = os.open(RUNTIME, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
        except FileNotFoundError:
            time.sleep(0.2)
            continue
        with os.fdopen(fd, "rb") as stream:
            info = os.fstat(stream.fileno())
            if not stat.S_ISREG(info.st_mode) or not 0 < info.st_size <= 16384:
                raise ValueError("Invalid Ringmeow connection status file.")
            return json.loads(stream.read(16385))
    raise ValueError("Timed out waiting for Ringmeow connection status.")


def dashboard_rules(config):
    port = config["webPort"]
    if type(port) is not int or (port not in (80, 443) and not 1024 <= port <= 65535) or 17000 <= port <= 17015:
        raise ValueError("Invalid Dashboard port.")
    yield ("allow", f"{port}/tcp"), DASHBOARD_TAG
    secondary = config.get("webSecondaryPort", 0)
    if secondary:
        if type(secondary) is not int or {port, secondary} != {80, 443} or (secondary == 80 and config.get("adminMode") != "both") or (secondary == 443 and config.get("adminMode") not in ("both", "https", "https-mtls")):
            raise ValueError("Invalid optional Dashboard port.")
        yield ("allow", f"{secondary}/tcp"), DASHBOARD_TAG


def rules(config):
    yield from dashboard_rules(config)
    address = ipaddress.IPv4Address(config["bind"])
    if address.is_loopback:
        return
    peers = list(dict.fromkeys(
        ipaddress.IPv4Address(item) for item in [config["peer"], *config.get("additionalPeers", [])]
    ))
    if len(peers) > 33 or not all(
        any(ip in network for network in PRIVATE_NETWORKS) for ip in [address, *peers]
    ):
        raise ValueError("Ringmeow firewall requires private IPv4 addresses.")
    port = config["sipPort"]
    if type(port) is not int or not 1024 <= port <= 65535 or 17000 <= port <= 17015:
        raise ValueError("Invalid SIP port.")
    protocol = {"tls": "tcp", "udp": "udp"}[config["sipProtocol"]]
    for peer in peers:
        for transport, ports, tag in ((protocol, str(port), SIP_TAG), ("udp", "17000:17015", RTP_TAG)):
            yield ("allow", "from", str(peer), "to", str(address), "port", ports, "proto", transport), tag


def main():
    args = sys.argv[1:]
    config = None
    if args[:1] == ["--startup"]:
        if len(args) != 2 or not args[1].isdigit() or int(args[1]) < 2:
            raise ValueError("Ringmeow exited before startup could be checked.")
        config = connection(int(args[1]))
    if not os.path.isfile(UFW):
        return
    with open("/run/ringmeow-ufw.lock", "a") as lock:
        import fcntl
        fcntl.flock(lock, fcntl.LOCK_EX)
        saved = saved_rules()
        if args == ["--remove"]:
            remove_saved_rules(saved)
            return
        config = config if config is not None else connection()
        desired = list(rules(config))
        existing = {command for command, comment in saved if comment not in MANAGED_TAGS}
        remove_saved_rules(saved)
        try:
            for rule, tag in desired:
                if " ".join(rule) not in existing:
                    ufw(*rule, "comment", tag)
        except (OSError, subprocess.SubprocessError):
            remove_saved_rules(saved_rules())
            raise


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, KeyError, subprocess.SubprocessError) as error:
        sys.exit(f"Ringmeow UFW setup failed: {error}")
