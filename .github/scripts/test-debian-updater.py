import importlib.util
import fcntl
from contextlib import nullcontext
import json
import os
import subprocess
import tempfile
import unittest
from datetime import datetime
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("auto_update", "installers/linux/auto-update.py")
updater = importlib.util.module_from_spec(spec)
spec.loader.exec_module(updater)


class DebianUpdaterTest(unittest.TestCase):
    def test_direct_rollback(self):
        with patch.object(updater, "download", return_value='{"tag_name":"v1.0.0-1"}') as fetch, patch.object(updater,"download_package",return_value=True):
            updater.find_rollback(Path("previous.deb"),"1.0.0-1")
            fetch.assert_called_once_with(updater.API+"/releases/tags/v1.0.0-1",updater.MAX_METADATA)
            with self.assertRaises(RuntimeError):
                updater.find_rollback(Path("previous.deb"),"2.0.0-1")

    def test_schedule_catches_up_once_daily_and_after_a_new_time(self):
        now = datetime(2026, 12, 8, 3, 15)
        self.assertTrue(updater.scheduled_today("03:15", now, "2026-12-07 03:15"))
        self.assertTrue(updater.scheduled_today("03:15", now, ""))
        self.assertTrue(updater.scheduled_today("03:00", now, "2026-12-07"))  # missed minute caught up
        self.assertFalse(updater.scheduled_today("03:15", now, "2026-12-08 03:15"))
        self.assertFalse(updater.scheduled_today("03:15", now, "2026-12-08"))  # older record: whole day
        self.assertTrue(updater.scheduled_today("03:15", now, "2026-12-08 01:00"))  # time changed after a check
        self.assertFalse(updater.scheduled_today("03:16", now, ""))  # not yet due
        self.assertFalse(updater.scheduled_today(None, now, ""))

    def test_manual_request_is_consumed_and_requires_a_release_tag(self):
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp) / "manual-update.json"
            with patch.object(updater, "MANUAL_UPDATE", path), \
                patch.object(updater.pwd, "getpwnam", return_value=SimpleNamespace(pw_uid=os.getuid())):
                self.assertIsNone(updater.take_manual_update())
                path.write_text(json.dumps("v2.0.0-1"))
                path.chmod(0o600)
                self.assertEqual(updater.take_manual_update(), "v2.0.0-1")
                self.assertFalse(path.exists())
                path.write_text(json.dumps("../unsigned.deb"))
                path.chmod(0o600)
                with self.assertRaisesRegex(ValueError, "Invalid requested"):
                    updater.take_manual_update()
                self.assertFalse(path.exists())

    def test_manual_update_verifies_the_requested_version_and_rollback(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            root.chmod(0o700)
            release = {"tag_name": "v2.0.0-1"}
            request = root / "manual-update.json"
            request.touch()
            requested = iter(["v2.0.0-1", "v1.5.0-1"])
            def consume():
                request.unlink()
                return next(requested)
            original_stat = Path.stat
            def root_stat(path, *args, **kwargs):
                value = original_stat(path, *args, **kwargs)
                return SimpleNamespace(st_uid=0, st_mode=value.st_mode) if path == root else value
            with patch.multiple(updater, ROOT=root, TRANSACTION=root / "pending", MANUAL_UPDATE=request), \
                patch.object(updater.os, "geteuid", return_value=0), \
                patch.object(Path, "stat", root_stat), \
                patch.object(updater, "take_manual_update", side_effect=consume), \
                patch.object(updater, "update_call_lock", side_effect=lambda: nullcontext(True)), \
                patch.object(updater, "configured_time") as schedule, \
                patch.object(updater, "run", side_effect=["amd64", "amd64"]), \
                patch.object(updater, "installed_package", return_value=("whatssip", "1.0.0-1")), \
                patch.object(updater, "download", return_value=json.dumps(release)), \
                patch.object(updater.subprocess, "run", return_value=SimpleNamespace(returncode=1)), \
                patch.object(updater, "download_package", return_value=True) as verify, \
                patch.object(updater, "find_rollback") as rollback, \
                patch.object(updater, "dashboard_ready"), \
                patch.object(updater, "apply") as apply:
                updater.main()
                request.touch()
                with self.assertRaisesRegex(RuntimeError, "no longer the latest stable version"):
                    updater.main()
                schedule.assert_not_called()
                verify.assert_called_once()
                rollback.assert_called_once()
                apply.assert_called_once()

    def test_due_automatic_retries_until_finished_and_preserves_opt_out(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            with patch.object(updater, "ROOT", root):
                now = datetime(2026, 12, 10, 3, 0)
                self.assertFalse(updater.due_automatic("03:00", now.replace(hour=2, minute=59)))
                self.assertTrue(updater.due_automatic("03:00", now))
                self.assertTrue(updater.due_automatic("03:00", now.replace(minute=18)))
                self.assertFalse(updater.due_automatic(None, now.replace(minute=19)))
                self.assertTrue(updater.due_automatic("03:00", now.replace(hour=23, minute=59)))
                updater.finish_automatic(now, "03:00")
                self.assertEqual((root / "last-check").read_text(), "2026-12-10 03:00\n")
                self.assertFalse(updater.due_automatic("03:00", now))
                self.assertFalse(updater.due_automatic("03:00", now.replace(minute=21)))
                self.assertTrue(updater.due_automatic("03:30", now.replace(minute=30)))
                self.assertTrue(updater.due_automatic("03:00", now.replace(day=11)))

    def test_call_lock_excludes_updater_and_new_calls(self):
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp) / "call.lock"
            path.touch(mode=0o644)
            with path.open("rb") as call, patch.object(updater, "CALL_LOCK", path), \
                patch.object(updater.os, "fstat", return_value=SimpleNamespace(st_uid=0, st_mode=0o100644)):
                fcntl.flock(call, fcntl.LOCK_EX | fcntl.LOCK_NB)
                with updater.update_call_lock() as idle:
                    self.assertFalse(idle)
                fcntl.flock(call, fcntl.LOCK_UN)
                with updater.update_call_lock() as idle:
                    self.assertTrue(idle)
                    with self.assertRaises(BlockingIOError):
                        fcntl.flock(call, fcntl.LOCK_EX | fcntl.LOCK_NB)
                fcntl.flock(call, fcntl.LOCK_EX | fcntl.LOCK_NB)

    def test_manual_request_waits_if_call_active(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            request = root / "manual-update.json"
            request.write_text('"v2.0.0-1"')
            original_stat = Path.stat
            def root_stat(path, *args, **kwargs):
                value = original_stat(path, *args, **kwargs)
                return SimpleNamespace(st_uid=0, st_mode=value.st_mode) if path == root else value
            with patch.multiple(updater, ROOT=root, TRANSACTION=root/"pending", MANUAL_UPDATE=request), \
                patch.object(updater.os, "geteuid", return_value=0), \
                patch.object(Path, "stat", root_stat), \
                patch.object(updater, "update_call_lock", side_effect=lambda: nullcontext(False)), \
                patch.object(updater, "take_manual_update") as take, \
                patch.object(updater, "download") as download:
                updater.main()
                take.assert_not_called()
                download.assert_not_called()
                self.assertTrue(request.exists())

    def test_update_rechecks_call_lock_after_verification(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            request = root / "manual-update.json"
            request.touch()
            release = {"tag_name":"v2.0.0-1"}
            original_stat = Path.stat
            def root_stat(path, *args, **kwargs):
                value = original_stat(path, *args, **kwargs)
                return SimpleNamespace(st_uid=0, st_mode=value.st_mode) if path == root else value
            def consume():
                if request.exists():
                    request.unlink()
                    return release["tag_name"]
                return None
            gates = iter([True, False, True, True])
            with patch.multiple(updater, ROOT=root, TRANSACTION=root/"pending", MANUAL_UPDATE=request), \
                patch.object(updater.os, "geteuid", return_value=0), \
                patch.object(Path, "stat", root_stat), \
                patch.object(updater, "update_call_lock", side_effect=lambda: nullcontext(next(gates))), \
                patch.object(updater, "take_manual_update", side_effect=consume), \
                patch.object(updater, "run", side_effect=["amd64","amd64"]), \
                patch.object(updater, "installed_package", return_value=("whatssip", "1.0.0-1")), \
                patch.object(updater, "download", return_value=json.dumps(release)), \
                patch.object(updater.subprocess, "run", return_value=SimpleNamespace(returncode=1)), \
                patch.object(updater, "download_package", return_value=True), \
                patch.object(updater, "find_rollback"), \
                patch.object(updater, "dashboard_ready"), \
                patch.object(updater, "apply") as apply:
                updater.main()
                apply.assert_not_called()
                self.assertTrue((root/"manual-deferred.json").exists())
                updater.main()
                apply.assert_called_once()
                self.assertFalse((root/"manual-deferred.json").exists())

    def test_rejects_unattested_package_before_install(self):
        with tempfile.TemporaryDirectory() as temp:
            candidate = Path(temp) / "candidate.deb"

            def run(*args, **kwargs):
                if args[0] == "curl":
                    candidate.write_bytes(b"candidate")
                elif args[:3] == (f"/usr/lib/ringmeow/{updater.VERIFIER_ARCH}/gh", "attestation", "verify"):
                    raise subprocess.CalledProcessError(1, args)
                else:
                    self.fail(f"Ran an unexpected command: {args}")

            release = {"tag_name": "v2.0.0", "assets": [{"name": updater.FILENAME, "size": 9}, {"name": updater.BUNDLE, "size": 30}]}
            with patch.object(updater, "run", side_effect=run):
                with self.assertRaises(subprocess.CalledProcessError):
                    updater.download_package(release, candidate)

    def test_failed_health_check_restores_old_files_and_package(self):
        with tempfile.TemporaryDirectory() as temp:
            base = Path(temp)
            root = base / "updater"
            root.mkdir()
            managed = (base / "lib" / "whatssip", base / "etc" / "whatssip")
            for path in managed:
                path.mkdir(parents=True)
                (path / "fixture").write_text("original")
            candidate, previous = base / "candidate.deb", base / "previous.deb"
            candidate.write_bytes(b"new")
            previous.write_bytes(b"old")
            used = []

            def run(*args, **kwargs):
                if args[0] == "cp":
                    return subprocess.run(args, check=True).stdout
                if args[0] == "dpkg-deb":
                    return "whatssip\n"
                self.assertEqual(args[0], "systemctl")

            def install(package):
                used.append(package.read_bytes())
                if used[-1] == b"new":
                    for path in managed:
                        (path / "fixture").write_text("changed")

            with patch.multiple(updater, ROOT=root, TRANSACTION=root / "pending", MANAGED_ROOTS=(base / "lib", base / "etc")), \
                patch.object(updater, "run", side_effect=run), \
                patch.object(updater, "install_package", side_effect=install), \
                patch.object(updater, "dashboard_ready", side_effect=[RuntimeError("not ready"), None]):
                with self.assertRaisesRegex(RuntimeError, "not ready"):
                    updater.apply(candidate, previous)
            self.assertEqual(used, [b"new", b"old"])
            self.assertFalse((root / "pending").exists())
            for path in managed:
                self.assertEqual((path / "fixture").read_text(), "original")



    def test_refuse_missing_offline_dependencies(self):
        with patch.object(updater, "package_field", return_value="whatssip"), \
            patch.object(updater, "run", return_value="Inst foreign\nInst whatssip\n"):
            with self.assertRaises(RuntimeError):
                updater.check_dependencies(Path("/tmp/candidate.deb"))

    def test_dependencies_allow_only_the_rename(self):
        def plan(text):
            return patch.object(updater, "run", return_value=text)
        with patch.object(updater, "package_field", return_value="ringmeow"):
            with plan("Remv whatssip [0.1.85-1]\nInst ringmeow (0.2.0-1 local)\n"):
                updater.check_dependencies(Path("/tmp/candidate.deb"), "whatssip")
            for text in ("Inst ringmeow (0.2.0-1 local)\n",
                         "Remv whatssip [0.1.85-1]\nRemv openssl [3]\nInst ringmeow (0.2.0-1 local)\n"):
                with plan(text), self.assertRaises(RuntimeError):
                    updater.check_dependencies(Path("/tmp/candidate.deb"), "whatssip")
        with patch.object(updater, "package_field", return_value="foreign"), plan("Inst foreign\nRemv whatssip\n"):
            with self.assertRaises(RuntimeError):
                updater.check_dependencies(Path("/tmp/candidate.deb"), "whatssip")

    def test_installed_package_finds_either_name(self):
        def query(states):
            def run(*args, **kwargs):
                if args[-1] in states:
                    return states[args[-1]]
                raise subprocess.CalledProcessError(1, args)
            return patch.object(updater, "run", side_effect=run)
        with query({"whatssip": "ii |0.1.85-1"}):
            self.assertEqual(updater.installed_package(), ("whatssip", "0.1.85-1"))
        with query({"whatssip": "rc |0.1.85-1", "ringmeow": "ii |0.2.0-1"}):
            self.assertEqual(updater.installed_package(), ("ringmeow", "0.2.0-1"))
        for states in ({}, {"whatssip": "ii |1", "ringmeow": "ii |2"}):
            with query(states), self.assertRaises(RuntimeError):
                updater.installed_package()

    def test_successful_rename_starts_and_checks_the_new_service(self):
        with tempfile.TemporaryDirectory() as temp:
            base = Path(temp)
            root = base / "updater"
            root.mkdir()
            managed = (base / "lib" / "whatssip", base / "etc" / "whatssip")
            for path in managed:
                path.mkdir(parents=True)
            candidate, previous = base / "candidate.deb", base / "previous.deb"
            candidate.write_bytes(b"ringmeow")
            previous.write_bytes(b"whatssip")
            calls = []

            def run(*args, **kwargs):
                if args[0] == "cp":
                    return subprocess.run(args, check=True).stdout
                if args[0] == "dpkg-deb":
                    return Path(args[2]).read_text() + "\n"
                calls.append(args)

            with patch.multiple(updater, ROOT=root, TRANSACTION=root / "pending", MANAGED_ROOTS=(base / "lib", base / "etc")), \
                patch.object(updater, "run", side_effect=run), \
                patch.object(updater, "install_package", side_effect=lambda package: calls.append(("install", package.read_text()))), \
                patch.object(updater, "dashboard_ready") as ready:
                updater.apply(candidate, previous)
            self.assertEqual(calls, [("systemctl", "stop", "whatssip.service"), ("install", "ringmeow"), ("systemctl", "start", "ringmeow.service")])
            ready.assert_called_once_with("ringmeow")
            self.assertFalse((root / "pending").exists())

    def test_failed_rename_removes_new_package_and_restores_old(self):
        with tempfile.TemporaryDirectory() as temp:
            base = Path(temp)
            root = base / "updater"
            root.mkdir()
            managed = (base / "lib" / "whatssip", base / "etc" / "whatssip")
            for path in managed:
                path.mkdir(parents=True)
                (path / "fixture").write_text("original")
            candidate, previous = base / "candidate.deb", base / "previous.deb"
            candidate.write_bytes(b"ringmeow")
            previous.write_bytes(b"whatssip")
            calls = []

            def run(*args, **kwargs):
                if args[0] == "cp":
                    return subprocess.run(args, check=True).stdout
                if args[0] == "dpkg-deb":
                    return Path(args[2]).read_text() + "\n"
                calls.append(args)
                if args == ("systemctl", "stop", "ringmeow.service"):
                    raise subprocess.CalledProcessError(5, args)  # never started

            def install(package):
                calls.append(("install", package.read_text()))
                if package.read_text() == "ringmeow":
                    for path in managed:
                        (path / "fixture").write_text("moved")
                    raise subprocess.CalledProcessError(1, "dpkg")

            with patch.multiple(updater, ROOT=root, TRANSACTION=root / "pending", MANAGED_ROOTS=(base / "lib", base / "etc")), \
                patch.object(updater, "run", side_effect=run), \
                patch.object(updater, "install_package", side_effect=install), \
                patch.object(updater, "dashboard_ready") as ready:
                with self.assertRaises(subprocess.CalledProcessError):
                    updater.apply(candidate, previous)
            self.assertEqual(calls, [
                ("systemctl", "stop", "whatssip.service"),
                ("install", "ringmeow"),
                ("systemctl", "stop", "ringmeow.service"),
                ("dpkg", "--remove", "ringmeow"),
                ("install", "whatssip"),
                ("systemctl", "start", "whatssip.service"),
            ])
            ready.assert_called_once_with("whatssip")
            self.assertFalse((root / "pending").exists())
            for path in managed:
                self.assertEqual((path / "fixture").read_text(), "original")

    def test_local_upload_never_installs_on_signature_failure(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            queue = root / "local-update"
            queue.mkdir()
            for name in ("candidate.deb", "candidate.deb.sigstore.json"):
                (queue / name).write_bytes(b"fixture")
            with patch.object(updater, "ROOT", root), patch.object(updater, "SCHEDULE", root/"schedule.json"), \
                patch.object(updater, "update_call_lock", return_value=nullcontext(True)), \
                patch.object(updater.pwd, "getpwnam", return_value=SimpleNamespace(pw_uid=os.getuid())), \
                patch.object(updater, "verify_signature", side_effect=RuntimeError("untrusted")), \
                patch.object(updater, "apply") as apply:
                with self.assertRaisesRegex(RuntimeError, "untrusted"):
                    updater.local_update()
                apply.assert_not_called()

    def legacy_fixture(self, base):
        legacy = base / "whatssip-updater"
        legacy.mkdir(mode=0o700)
        root = base / "ringmeow-updater"
        root.mkdir(mode=0o700)
        settings = base / "ringmeow-update-settings"
        settings.mkdir()
        old_settings = base / "whatssip-update-settings"
        old_settings.symlink_to(settings.name)
        lock = base / "ringmeow-call.lock"
        lock.write_text("")
        old_lock = base / "whatssip-call.lock"
        os.link(lock, old_lock)
        return dict(LEGACY_ROOT=legacy, ROOT=root, LEGACY_SETTINGS=old_settings,
                    LEGACY_CALL_LOCK=old_lock, CALL_LOCK=lock)

    def test_rename_is_finished_and_the_old_package_purged(self):
        with tempfile.TemporaryDirectory() as temp:
            paths = self.legacy_fixture(Path(temp))
            (paths["LEGACY_ROOT"] / "last-check").write_text("2026-12-15 03:00\n")
            with patch.multiple(updater, **paths), patch.object(updater, "purge_old_package") as purge:
                self.assertTrue(updater.finish_rename())
            purge.assert_called_once_with()
            self.assertFalse(paths["LEGACY_ROOT"].exists())
            self.assertFalse(paths["LEGACY_SETTINGS"].is_symlink())
            self.assertFalse(paths["LEGACY_CALL_LOCK"].exists())
            self.assertTrue(paths["CALL_LOCK"].exists())
            self.assertEqual((paths["ROOT"] / "last-check").read_text(), "2026-12-15 03:00\n")
            with patch.multiple(updater, **paths):
                self.assertTrue(updater.finish_rename())  # nothing left to do

    def test_rename_waits_while_the_old_updater_runs(self):
        with tempfile.TemporaryDirectory() as temp:
            paths = self.legacy_fixture(Path(temp))
            with (paths["LEGACY_ROOT"] / "update.lock").open("a") as held:
                fcntl.flock(held, fcntl.LOCK_EX)
                with patch.multiple(updater, **paths), patch.object(updater, "purge_old_package") as purge:
                    self.assertFalse(updater.finish_rename())
                purge.assert_not_called()
            self.assertTrue(paths["LEGACY_SETTINGS"].is_symlink())

    def test_unfinished_update_of_the_old_updater_is_rolled_back(self):
        with tempfile.TemporaryDirectory() as temp:
            paths = self.legacy_fixture(Path(temp))
            pending = paths["LEGACY_ROOT"] / "pending"
            pending.mkdir()
            with patch.multiple(updater, **paths), \
                patch.object(updater, "update_call_lock", return_value=nullcontext(True)), \
                patch.object(updater, "report"), \
                patch.object(updater, "purge_old_package") as purge, \
                patch.object(updater, "rollback") as rollback:
                self.assertFalse(updater.finish_rename())
            rollback.assert_called_once_with(pending)
            purge.assert_not_called()

    def test_old_package_is_purged_only_without_its_data(self):
        with tempfile.TemporaryDirectory() as temp:
            for state, expect in (("rc ", True), ("ic ", True), ("ii ", False)):
                calls = []
                def run(*args, **kwargs):
                    calls.append(args)
                    return state
                with patch.object(updater, "run", side_effect=run), patch.object(updater, "Path", side_effect=lambda p: Path(temp) / Path(p).name):
                    updater.purge_old_package()
                self.assertEqual(("dpkg", "--purge", "whatssip", ) in [c[:3] for c in calls], expect, state)
            (Path(temp) / "whatssip").mkdir()
            calls = []
            with patch.object(updater, "run", side_effect=lambda *a, **k: calls.append(a) or "rc "), \
                patch.object(updater, "Path", side_effect=lambda p: Path(temp) / Path(p).name):
                updater.purge_old_package()
            self.assertNotIn(("dpkg", "--purge", "whatssip"), [c[:3] for c in calls])

if __name__ == "__main__":
    unittest.main()
