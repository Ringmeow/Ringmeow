import importlib.util
import ipaddress
import json
import os
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.dont_write_bytecode = True  # keep installers/linux free of __pycache__
spec = importlib.util.spec_from_file_location("linux_firewall", "installers/linux/firewall.py")
firewall = importlib.util.module_from_spec(spec)
spec.loader.exec_module(firewall)

BASE = {"bind": "192.168.50.10", "sipPort": 5060, "sipProtocol": "udp", "webPort": 8443}


def sip_sources(config):
    return [rule[2] for rule, tag in firewall.rules(config) if tag == firewall.SIP_TAG]


class LinuxFirewallTest(unittest.TestCase):
    """Never calls ufw: checks the rules worked out from the status file."""

    def test_exact_addresses(self):
        config = dict(BASE, peer="192.168.50.20", additionalPeers=["192.168.50.21"])
        self.assertEqual(sip_sources(config), ["192.168.50.20", "192.168.50.21"])

    def test_home_network_admits_the_network_once(self):
        config = dict(BASE, sipNetwork="192.168.50.0/24", additionalPeers=["192.168.50.21", "10.0.0.5"])
        self.assertEqual(sip_sources(config), ["192.168.50.0/24", "10.0.0.5"])
        rtp = [rule for rule, tag in firewall.rules(config) if tag == firewall.RTP_TAG]
        self.assertIn(("allow", "from", "192.168.50.0/24", "to", "192.168.50.10", "port", "17000:17015", "proto", "udp"), rtp)

    def test_more_sound_ports(self):
        config = dict(BASE, peer="192.168.50.20")
        for last, ports in ((None, "17000:17015"), (17015, "17000:17015"), (17127, "17000:17127")):
            given = config if last is None else dict(config, soundLast=last)
            rtp = [rule for rule, tag in firewall.rules(given) if tag == firewall.RTP_TAG]
            self.assertEqual([rule[rule.index("port") + 1] for rule in rtp], [ports])
        for last in (17014, 65535, "17127", True):
            with self.subTest(last=last), self.assertRaises(ValueError):
                list(firewall.rules(dict(config, soundLast=last)))

    def test_home_network_without_a_saved_device(self):
        self.assertEqual(sip_sources(dict(BASE, sipNetwork="192.168.50.0/24")), ["192.168.50.0/24"])

    def test_rejected_networks(self):
        for network in ("0.0.0.0/0", "192.168.0.0/15", "8.8.8.0/24", "192.168.51.0/24", "192.168.50.0/31", "192.168.50.1/24"):
            with self.subTest(network=network), self.assertRaises(ValueError):
                list(firewall.rules(dict(BASE, sipNetwork=network)))

    def test_nothing_to_allow(self):
        with self.assertRaises(ValueError):
            list(firewall.rules(dict(BASE)))

    def test_refresh_ignores_a_stopped_service(self):
        with tempfile.TemporaryDirectory() as folder:
            path = os.path.join(folder, "connection.json")
            with patch.object(firewall, "RUNTIME", path):
                self.assertIsNone(firewall.current_connection())
                with open(path, "w") as stream:
                    json.dump(dict(BASE, pid=os.getpid(), peer="192.168.50.20"), stream)
                self.assertEqual(firewall.current_connection()["peer"], "192.168.50.20")
                with patch.object(firewall.os, "kill", side_effect=ProcessLookupError):
                    self.assertIsNone(firewall.current_connection())
                with open(path, "w") as stream:
                    json.dump(dict(BASE, pid="1"), stream)
                with self.assertRaises(ValueError):
                    firewall.current_connection()


if __name__ == "__main__":
    unittest.main()
