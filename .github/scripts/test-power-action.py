import importlib.machinery
import importlib.util
import os
import tempfile
import time
import sys
import unittest
from unittest.mock import patch

sys.dont_write_bytecode = True  # keep installers/linux free of __pycache__
loader = importlib.machinery.SourceFileLoader("power_action", "installers/linux/power-action")
spec = importlib.util.spec_from_loader("power_action", loader)
power = importlib.util.module_from_spec(spec)
loader.exec_module(power)


class PowerActionTest(unittest.TestCase):
    """Never calls systemctl: every case checks the request with a mock power manager."""

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.folder = self.temp.name
        os.chmod(self.folder, 0o711)
        self.path = os.path.join(self.folder, "power-request")
        self.uid = os.getuid()

    def tearDown(self):
        self.temp.cleanup()

    def write(self, data=b"reboot\n", mode=0o600, age=0):
        with open(self.path, "wb") as request:
            request.write(data)
        os.chmod(self.path, mode)
        if age:
            past = time.time() - age
            os.utime(self.path, (past, past))

    def paths(self):
        owner = type("Owner", (), {"pw_uid": self.uid})
        stack = __import__("contextlib").ExitStack()
        stack.enter_context(patch.object(power, "REQUEST", self.path))
        stack.enter_context(patch.object(power, "RUNTIME", self.folder))
        stack.enter_context(patch.object(power.pwd, "getpwnam", return_value=owner))
        return stack

    def take(self, owner=None):
        return power.take_request(self.path, self.folder, self.uid if owner is None else owner)

    def test_fresh_exact_request_is_used_once(self):
        self.write(b"shutdown\n")
        self.assertEqual(self.take(), ("poweroff", ""))
        self.assertFalse(os.path.exists(self.path))
        self.assertEqual(self.take(), (None, "no request"))
        self.write(b"reboot\n")
        self.assertEqual(self.take()[0], "reboot")

    def test_invalid_requests_are_refused_and_removed(self):
        cases = {
            "stale": dict(age=power.MAX_AGE + 5),
            "extra text": dict(data=b"reboot\nshutdown\n"),
            "no newline": dict(data=b"reboot"),
            "other word": dict(data=b"halt\n"),
            "empty": dict(data=b""),
            "group writable": dict(mode=0o620),
        }
        for name, request in cases.items():
            with self.subTest(name):
                self.write(**request)
                verb, reason = self.take()
                self.assertIsNone(verb)
                self.assertNotEqual(reason, "no request")
                self.assertFalse(os.path.exists(self.path))

    def test_wrong_owner_is_refused(self):
        self.write()
        verb, reason = self.take(owner=self.uid + 1)
        self.assertIsNone(verb)
        # As root the folder may belong to root, so the file check refuses it;
        # otherwise the folder itself already belongs to the wrong user.
        self.assertIn(reason, ("the request has the wrong owner or permissions", "the request folder is not safe"))

    def test_links_are_refused_without_touching_the_target(self):
        target = os.path.join(self.folder, "target")
        with open(target, "wb") as file:
            file.write(b"reboot\n")
        os.symlink(target, self.path)
        self.assertIsNone(self.take()[0])
        self.assertFalse(os.path.lexists(self.path))
        self.assertTrue(os.path.exists(target))
        os.link(target, self.path)
        self.assertEqual(self.take(), (None, "the request is not a single regular file"))
        self.assertTrue(os.path.exists(target))

    def test_directory_and_fifo_are_refused(self):
        os.mkfifo(self.path, 0o600)
        self.assertIsNone(self.take()[0])
        self.assertFalse(os.path.exists(self.path))

    def test_unsafe_folder_is_refused(self):
        self.write()
        os.chmod(self.folder, 0o777)
        self.assertEqual(self.take(), (None, "the request folder is not safe"))

    def test_main_checks_the_host_before_any_power_call(self):
        self.write()
        with patch.object(power, "REQUEST", self.path), patch.object(power, "host_allows", return_value=False), \
                patch.object(power, "log"), patch.object(power.os, "execvp") as manager:
            self.assertEqual(power.main(), 0)
        manager.assert_not_called()
        self.assertFalse(os.path.exists(self.path))

    def test_main_hands_a_valid_request_to_the_power_manager(self):
        self.write(b"shutdown\n")
        with self.paths(), patch.object(power, "host_allows", return_value=True), \
                patch.object(power, "log") as log, patch.object(power.os, "execvp") as manager:
            power.main()
        manager.assert_called_once_with("systemctl", ["systemctl", "poweroff"])
        log.assert_called_once_with("Dashboard requested machine shutdown")

    def test_main_ignores_an_invalid_request(self):
        self.write(b"halt\n")
        with self.paths(), patch.object(power, "host_allows", return_value=True), \
                patch.object(power, "log") as log, patch.object(power.os, "execvp") as manager:
            self.assertEqual(power.main(), 0)
        manager.assert_not_called()
        log.assert_called_once_with("Ignored invalid machine power request: the request is not an exact action")


if __name__ == "__main__":
    unittest.main()
