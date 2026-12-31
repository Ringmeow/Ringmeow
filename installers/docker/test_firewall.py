import ipaddress
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch
import firewall

class FirewallTests(unittest.TestCase):
    def test_legacy_and_managed(self):
        with tempfile.TemporaryDirectory() as directory:
            config = Path(directory) / "config"
            config.write_text("192.168.0.101 192.168.0.254\n")
            with patch.object(firewall, "CONFIG", config):
                legacy = firewall.parse("udp 5060")
                self.assertEqual(legacy[3], [ipaddress.IPv4Address("192.168.0.254")])
                managed = firewall.parse("udp 5060 192.168.0.101 192.168.0.254 192.168.0.118")
                self.assertEqual(firewall.parse(firewall.serialise(*managed)), managed)
                with patch.object(firewall.subprocess, "run") as run:
                    firewall.update(*managed, check_only=True)
                    rules = run.call_args.kwargs["input"]
                    self.assertIn("ip saddr != { 192.168.0.254, 192.168.0.118 }", rules)
                    self.assertIn("udp dport 17000-17015", rules)
                    self.assertIn("-c", run.call_args.args[0])
                for request in ("udp 5060 192.168.0.102 192.168.0.254", "udp 5060 192.168.0.101 8.8.8.8", "udp 5060 192.168.0.101 127.0.0.1", "udp 5060 192.168.0.101 192.168.0.101", "udp 17000", "tcp 443"):
                    with self.subTest(request=request), self.assertRaises(ValueError):
                        firewall.parse(request)


    def test_home_network(self):
        with tempfile.TemporaryDirectory() as directory:
            config = Path(directory) / "config"
            config.write_text("192.168.0.101 192.168.0.254\n")
            with patch.object(firewall, "CONFIG", config):
                managed = firewall.parse("udp 5060 192.168.0.101 192.168.0.0/24 192.168.0.118 10.1.2.3")
                self.assertEqual(managed[3], [ipaddress.IPv4Network("192.168.0.0/24"), ipaddress.IPv4Address("10.1.2.3")])
                self.assertEqual(firewall.parse(firewall.serialise(*managed)), managed)
                with patch.object(firewall.subprocess, "run") as run:
                    firewall.update(*managed)
                    self.assertIn("ip saddr != { 192.168.0.0/24, 10.1.2.3 }", run.call_args.kwargs["input"])
                for request in ("udp 5060 192.168.0.101 0.0.0.0/0", "udp 5060 192.168.0.101 192.168.1.0/24", "udp 5060 192.168.0.101 192.168.0.0/24 10.0.0.0/24",
                                "udp 5060 192.168.0.101 8.8.8.0/24", "udp 5060 192.168.0.101 192.168.0.0/31", "udp 5060 192.168.0.101 192.168.0.1/24"):
                    with self.subTest(request=request), self.assertRaises(ValueError):
                        firewall.parse(request)

if __name__ == "__main__":
    unittest.main()
