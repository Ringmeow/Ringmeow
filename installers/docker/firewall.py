#!/usr/bin/python3
"""Synchronise Ringmeow's approved SIP and media peers on a Docker host."""
import fcntl
import ipaddress
import os
import shutil
import socket
import struct
import subprocess
import sys
from pathlib import Path

STATE = Path("/var/lib/ringmeow-sip-firewall")
CONFIG = Path("/etc/ringmeow-sip-firewall.conf")
# one-time move: begin
# Docker hosts set up before 1.0.5 keep this helper's files and nftables table
# under the product's earlier name. Remove once every host has run 1.0.5.
EARLIER = ((Path("/var/lib/whatssip-sip-firewall"), "STATE"), (Path("/etc/whatssip-sip-firewall.conf"), "CONFIG"))
EARLIER_TABLE = "add table inet whatssip_sip\ndelete table inet whatssip_sip\n"


def move_earlier_files():
    """Give the earlier files their current names, or drop them when current ones exist."""
    for old, name in EARLIER:
        new = globals()[name]
        if old.is_symlink():
            old.unlink()
        elif not old.exists():
            continue
        elif new.exists() or new.is_symlink():
            shutil.rmtree(old) if old.is_dir() else old.unlink()
        else:
            old.rename(new)
# one-time move: end
APP_UID = 10001
CREDENTIALS = struct.Struct("3i")
PRIVATE = tuple(ipaddress.IPv4Network(v) for v in ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "127.0.0.0/8"))


def private(value):
    addr = ipaddress.IPv4Address(value)
    if not any(addr in network for network in PRIVATE):
        raise ValueError("only private IPv4 peers are supported")
    return addr


def home_network(value, bind):
    """A private home network of /16 to /30 that contains the host address."""
    network = ipaddress.IPv4Network(value)
    if bind.is_loopback or not 16 <= network.prefixlen <= 30 or bind not in network or not any(
            network.subnet_of(n) for n in PRIVATE[:3]):
        raise ValueError("invalid SIP home network")
    return network


def parse(value):
    protocol, raw_port, *devices = value.split()
    port = int(raw_port)
    if protocol not in ("tcp", "udp") or not 1024 <= port <= 65535 or 17000 <= port <= 17015:
        raise ValueError("invalid SIP firewall request")
    bind, primary = map(private, CONFIG.read_text().split())
    if devices:
        if not 2 <= len(devices) <= 23 or private(devices[0]) != bind:
            raise ValueError("invalid or changed host address")
        networks = [home_network(d, bind) for d in devices[1:] if "/" in d]
        if len(networks) > 1:
            raise ValueError("only one SIP home network supported")
        peers = list(dict.fromkeys(private(d) for d in devices[1:] if "/" not in d))
        if networks:
            # Addresses inside the network are already admitted; nft refuses overlaps.
            peers = [networks[0], *(p for p in peers if p not in networks[0])]
    else:
        peers = [primary]
    if any(isinstance(p, ipaddress.IPv4Address) and (p.is_loopback != bind.is_loopback or (p == bind and not bind.is_loopback)) for p in peers):
        raise ValueError("incompatible SIP peer")
    if bind.is_loopback and len(peers) != 1:
        raise ValueError("only one loopback peer supported")
    return protocol, port, bind, peers


def serialise(protocol, port, bind, peers):
    return f"{protocol} {port} {bind} " + " ".join(map(str, peers)) + "\n"


def update(protocol, port, bind, peers, check_only=False):
    addresses = ", ".join(map(str, peers))
    rules = EARLIER_TABLE + f"""add table inet ringmeow_sip
flush table inet ringmeow_sip
add chain inet ringmeow_sip input {{ type filter hook input priority -10; policy accept; }}
add rule inet ringmeow_sip input ip daddr {bind} {protocol} dport {port} ip saddr != {{ {addresses} }} counter drop
add rule inet ringmeow_sip input ip daddr {bind} udp dport 17000-17015 ip saddr != {{ {addresses} }} counter drop
"""
    command = ["/usr/sbin/nft"]
    if check_only:
        command.append("-c")
    subprocess.run([*command, "-f", "-"], input=rules, text=True, check=True, timeout=3)


def serve():
    with socket.socket(fileno=os.dup(0)) as client:
        _, uid, _ = CREDENTIALS.unpack(client.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, CREDENTIALS.size))
        if uid != APP_UID:
            return
        client.settimeout(2)
        try:
            with client.makefile("rb") as request:
                data = request.readline(512)
            if not data.endswith(b"\n"):
                raise ValueError("incomplete SIP firewall request")
            action, payload = data.decode("ascii").split(maxsplit=1)
            if action not in ("apply", "check", "apply-devices", "check-devices"):
                raise ValueError("invalid SIP firewall action")
            with (STATE / "lock").open("a") as lock:
                fcntl.flock(lock, fcntl.LOCK_EX)
                if action.endswith("-devices") and len(payload.split()) < 4:
                    raise ValueError("missing SIP devices")
                if not action.endswith("-devices"):
                    if len(payload.split()) != 2:
                        raise ValueError("invalid legacy request")
                    _, _, bind, peers = parse((STATE / "port").read_text())
                    payload += f" {bind} " + " ".join(map(str, peers))
                args = parse(payload)
                if action.startswith("check"):
                    update(*args, check_only=True)
                else:
                    pending = STATE / "pending"
                    pending.write_text(serialise(*args))
                    update(*args)
                    pending.replace(STATE / "port")
            client.sendall(b"OK\n")
        except (OSError, ValueError, subprocess.SubprocessError) as exc:
            print(f"Could not synchronize the SIP rule: {exc}", file=sys.stderr)
            client.sendall(b"ERROR\n")


if __name__ == "__main__":
    move_earlier_files()
    if sys.argv[1:] == ["--restore"]:
        update(*parse((STATE / "port").read_text()))
    else:
        serve()
