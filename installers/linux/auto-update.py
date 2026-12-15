#!/usr/bin/python3
"""Update the Debian package using only attested Ringmeow releases."""

import fcntl
import http.client
import json
import os
import pwd
import re
import shutil
import ssl
import stat
import subprocess
import tempfile
import time
from datetime import datetime
from contextlib import contextmanager
from pathlib import Path

REPO = "Ringmeow/Ringmeow"
# New releases are signed by REPO. The older names stay trusted only for
# packages released before the move (for example the rollback copy kept by
# Upgrade from file); downloads always come from REPO.
RELEASE_SIGNERS = (REPO, "WhatsSIP/WhatsSIP", "JohnWallerUK/WhatsSIP")
WORKFLOW_PATH = ".github/workflows/unix-installers.yml"
SOURCE_REF = "refs/heads/main"
API = f"https://api.github.com/repos/{REPO}"
ROOT = Path("/var/lib/ringmeow-updater")
SCHEDULE = Path("/var/lib/ringmeow-update-settings/schedule.json")
MANUAL_UPDATE = Path("/var/lib/ringmeow-update-settings/manual-update.json")
TRANSACTION = ROOT / "pending"
CALL_LOCK = Path("/var/lib/ringmeow-call.lock")
# The updater of the old "whatssip" package kept its state here, and may be
# the one that installed this package. See finish_rename().
LEGACY_ROOT = Path("/var/lib/whatssip-updater")
LEGACY_SETTINGS = Path("/var/lib/whatssip-update-settings")
LEGACY_CALL_LOCK = Path("/var/lib/whatssip-call.lock")
MAX_PACKAGE = 100 * 1024 * 1024
MAX_METADATA = 2 * 1024 * 1024
FILENAME = "Ringmeow.deb"
BUNDLE = FILENAME + ".sigstore.json"
# Ringmeow was called WhatsSIP. The "ringmeow" package replaces "whatssip"
# (Conflicts/Replaces), signed by the same repository. This updater accepts
# either name, takes service and data paths from the package it installs or
# restores, and can roll back across the rename.
PACKAGES = ("whatssip", "ringmeow")
VERIFIER_ARCH = {"x86_64": "amd64", "aarch64": "arm64"}.get(os.uname().machine)
TAG = re.compile(r"^v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9]+)?$")


def run(*args, timeout=120, capture=False):
    return subprocess.run(args, check=True, text=True, capture_output=capture, timeout=timeout).stdout


def download(url, size, destination=None):
    args = ["curl", "--disable", "--fail", "--silent", "--show-error", "--location",
            "--proto", "=https", "--proto-redir", "=https", "--max-time", "90",
            "--max-filesize", str(size)]
    if destination is not None:
        args.extend(("--output", str(destination)))
    return run(*args, "--", url, capture=destination is None)


def package_field(package, field):
    return run("dpkg-deb", "--field", str(package), field, capture=True).strip()


def installed_package():
    """Return (name, version) of the one installed Ringmeow (or WhatsSIP) package."""
    found = []
    for name in PACKAGES:
        try:
            state = run("dpkg-query", "-W", "-f=${db:Status-Abbrev}|${Version}", name, capture=True)
        except subprocess.CalledProcessError:
            continue
        status, _, version = state.partition("|")
        if status.startswith("ii"):
            found.append((name, version.strip()))
    if len(found) != 1:
        raise RuntimeError("Expected exactly one installed Ringmeow package.")
    return found[0]


def service_of(name):
    return f"{name}.service"


MANAGED_ROOTS = (Path("/var/lib"), Path("/etc"))


def managed_paths(name):
    return tuple(root / name for root in MANAGED_ROOTS)


def service_uid():
    """The service account owns the Dashboard's update requests. It is renamed
    from whatssip to ringmeow, keeping its number."""
    for name in ("ringmeow", "whatssip"):
        try:
            return pwd.getpwnam(name).pw_uid
        except KeyError:
            continue
    raise KeyError("The Ringmeow service account does not exist.")


def download_package(release, destination, verifier=None):
    tag = release["tag_name"]
    if release.get("draft") or release.get("prerelease") or not TAG.fullmatch(tag):
        return False
    for name, limit in ((FILENAME, MAX_PACKAGE), (BUNDLE, MAX_METADATA)):
        matching = [item for item in release["assets"] if item["name"] == name]
        if len(matching) != 1 or not 0 < matching[0]["size"] <= limit:
            return False
    url = f"https://github.com/{REPO}/releases/download/{tag}"
    bundle = destination.with_suffix(".sigstore.json")
    download(f"{url}/{FILENAME}", MAX_PACKAGE, destination)
    download(f"{url}/{BUNDLE}", MAX_METADATA, bundle)
    if VERIFIER_ARCH is None:
        raise RuntimeError("The update verifier is unavailable on this architecture.")
    verify_signature(destination, bundle, verifier)
    if (package_field(destination, "Package") not in PACKAGES
            or package_field(destination, "Architecture") != "all"
            or package_field(destination, "Version") != tag.removeprefix("v")):
        raise RuntimeError("The verified Debian package does not match the release.")
    return True


def verify_signature(destination, bundle, verifier=None, offline=False):
    verifier = verifier or f"/usr/lib/ringmeow/{VERIFIER_ARCH}/gh"
    options = ["--custom-trusted-root", "/usr/lib/ringmeow/trusted-root.jsonl"] if offline else []
    for signer in RELEASE_SIGNERS:
        try:
            run(verifier, "attestation", "verify", str(destination), "--repo", signer,
                "--bundle", str(bundle),
                "--cert-identity", f"https://github.com/{signer}/{WORKFLOW_PATH}@{SOURCE_REF}",
                "--source-ref", SOURCE_REF, "--deny-self-hosted-runners", *options)
        except subprocess.CalledProcessError:
            if signer == RELEASE_SIGNERS[-1]:
                raise
        else:
            break
def check_dependencies(package, installed="ringmeow"):
    name = package_field(package, "Package")
    # Renaming removes the old package in favour of the new one; nothing else
    # may be installed or removed.
    allowed = [("Inst", name)] if name == installed else [("Inst", name), ("Remv", installed)]
    plan = run("apt-get", "-s", "--no-download", "--no-remove", "install", str(package), capture=True)
    changes = [tuple(line.split()[:2]) for line in plan.splitlines() if line.startswith(("Inst ", "Remv "))]
    if sorted(changes) != sorted(allowed) or name not in PACKAGES:
        raise RuntimeError("Offline dependencies unavailable or unexpected package changes")


def checked_copy(directory, name, target, limit):
    fd = os.open(name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=directory)
    with os.fdopen(fd, "rb") as source:
        info = os.fstat(fd)
        if (not stat.S_ISREG(info.st_mode) or info.st_uid != service_uid()
                or not 0 < info.st_size <= limit):
            raise ValueError("Invalid local update input")
        data = source.read(limit + 1)
        if len(data) != info.st_size:
            raise ValueError("Local update input changed")
        target.write_bytes(data)


def local_update():
    upload = SCHEDULE.parent / "local-update"
    if upload.is_symlink() or (upload.exists() and not upload.is_dir()):
        print("Ignoring invalid local update entry")
        return False
    if not upload.exists():
        return False
    with update_call_lock() as idle:
        if not idle:
            print("Local update deferred during an active call")
            return True
    with tempfile.TemporaryDirectory(dir=ROOT) as tmp:
        stage = Path(tmp)
        source = os.open(upload, os.O_DIRECTORY | os.O_NOFOLLOW | os.O_RDONLY)
        try:
            for name in ("candidate.deb", "previous.deb"):
                package = stage / name
                bundle = stage / (name + ".sigstore.json")
                checked_copy(source, name, package, MAX_PACKAGE)
                checked_copy(source, bundle.name, bundle, MAX_METADATA)
                verify_signature(package, bundle, offline=True)
                if (package_field(package, "Package") not in PACKAGES
                        or package_field(package, "Architecture") != "all"
                        or not TAG.fullmatch("v" + package_field(package, "Version"))):
                    raise RuntimeError("Incompatible offline update")
            installed, current = installed_package()
            candidate, previous = stage / "candidate.deb", stage / "previous.deb"
            if (package_field(previous, "Version") != current or package_field(previous, "Package") != installed
                    or run("dpkg", "--print-architecture", capture=True).strip() not in ("amd64", "arm64")):
                raise RuntimeError("No matching rollback or unsupported host")
            run("dpkg", "--compare-versions", package_field(candidate, "Version"), "gt", current)
            check_dependencies(candidate, installed)
            dashboard_ready(installed)
            with update_call_lock() as idle:
                if not idle:
                    return True
                apply(candidate, previous)
        finally:
            os.close(source)
        shutil.rmtree(upload)
        report("Verified local upgrade installed.")
    return True


def dashboard_ready(name="ringmeow"):
    runtime_path = Path("/run") / name / "connection.json"
    reason = "unexpected response"
    for _ in range(30):
        try:
            fd = os.open(runtime_path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
            with os.fdopen(fd, "rb") as runtime:
                info = os.fstat(runtime.fileno())
                if not stat.S_ISREG(info.st_mode) or info.st_size > 16384:
                    raise ValueError("Unexpected dashboard runtime file.")
                status = json.loads(runtime.read(16384))
            port = status["webPort"]
            pid = run("systemctl", "show", "-p", "MainPID", "--value", service_of(name), capture=True).strip()
            if (type(port) is not int or (port not in (80, 443) and not 1024 <= port <= 65535)
                    or not pid.isdecimal() or int(pid) != status["pid"] or pid == "0"):
                raise ValueError("Dashboard runtime is not current.")
            mode = status["adminMode"]
            if mode in ("https", "https-mtls"):
                tls = managed_paths(name)[0] / "tls"
                cert = tls / "loopback.crt"
                ctx = ssl.create_default_context(cafile=str(cert if cert.exists() else tls / "server.crt"))
                ctx.verify_flags |= ssl.VERIFY_X509_PARTIAL_CHAIN
                conn = http.client.HTTPSConnection("127.0.0.1", port, timeout=2, context=ctx)
            else:
                conn = http.client.HTTPConnection("127.0.0.1", port, timeout=2)
            try:
                if mode == "https-mtls":
                    conn.connect()
                    return
                conn.request("GET", "/login")
                if conn.getresponse().status == 200:
                    return
            finally:
                conn.close()
        except (OSError, ValueError, KeyError, subprocess.SubprocessError, http.client.HTTPException) as error:
            reason = str(error)
        time.sleep(1)
    raise RuntimeError(f"The updated local dashboard did not become ready: {reason}")


def install_package(package):
    run("dpkg", "--force-confold", "--install", str(package), timeout=300)


def rollback(transaction=None):
    transaction = TRANSACTION if transaction is None else transaction
    previous = transaction / "previous.deb"
    old = package_field(previous, "Package")
    new = (transaction / "candidate-name").read_text().strip() if (transaction / "candidate-name").exists() else old
    if old not in PACKAGES or new not in PACKAGES:
        raise RuntimeError("Invalid Ringmeow update transaction.")
    try:
        run("systemctl", "stop", service_of(new))
    except subprocess.CalledProcessError:
        if new == old:
            raise  # after a failed rename the new service may not exist
    if new != old:
        # Undo a rename: the new package conflicts with the old one, so it
        # must go before the old one can be reinstalled. Removing (not
        # purging) keeps its data.
        run("dpkg", "--remove", new, timeout=300)
    for path in managed_paths(old):
        saved = transaction / path.parent.name / path.name
        if path.is_symlink():
            raise RuntimeError(f"Refusing to restore through symlink {path}.")
        if path.exists():
            shutil.rmtree(path)
        run("cp", "-a", "--", str(saved), str(path))
    install_package(previous)
    run("systemctl", "start", service_of(old))
    dashboard_ready(old)
    shutil.rmtree(transaction)


def apply(candidate, previous):
    old, new = package_field(previous, "Package"), package_field(candidate, "Package")
    if old not in PACKAGES or new not in PACKAGES:
        raise RuntimeError("Unexpected package name.")
    for path in managed_paths(old):
        if path.is_symlink() or not path.is_dir():
            raise RuntimeError(f"Invalid Ringmeow backup directory {path}.")
    run("systemctl", "stop", service_of(old))
    try:
        with tempfile.TemporaryDirectory(prefix="backup-", dir=ROOT) as stage_name:
            stage = Path(stage_name)
            for path in managed_paths(old):
                (stage / path.parent.name).mkdir(exist_ok=True)
                run("cp", "-a", "--", str(path), str(stage / path.parent.name))
            shutil.copyfile(previous, stage / "previous.deb")
            (stage / "candidate-name").write_text(new + "\n")
            os.rename(stage, TRANSACTION)
    except BaseException:
        run("systemctl", "start", service_of(old))
        raise
    try:
        install_package(candidate)
        run("systemctl", "start", service_of(new))
        dashboard_ready(new)
    except BaseException:
        rollback()
        raise
    shutil.rmtree(TRANSACTION)


def find_rollback(destination, current):
    tag = "v" + current
    if not TAG.fullmatch(tag):
        raise RuntimeError("No stable rollback for this version")
    release = json.loads(download(f"{API}/releases/tags/{tag}", MAX_METADATA))
    if release.get("tag_name") != tag or not download_package(release, destination):
        raise RuntimeError("No attested package for the installed version is available for rollback.")


def read_update_setting(path, size):
    try:
        fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    except FileNotFoundError:
        return None
    with os.fdopen(fd, "rb") as file:
        info = os.fstat(file.fileno())
        owner = service_uid()
        if (not stat.S_ISREG(info.st_mode) or info.st_uid != owner
                or stat.S_IMODE(info.st_mode) != 0o600 or not 0 < info.st_size <= size):
            raise ValueError("Invalid Ringmeow update settings file.")
        return json.loads(file.read(size))


def configured_time():
    scheduled = read_update_setting(SCHEDULE, 32)
    if scheduled is not None and (not isinstance(scheduled, str)
            or not re.fullmatch(r"(?:[01][0-9]|2[0-3]):[0-5][0-9]", scheduled)):
        raise ValueError("Invalid automatic update time.")
    return scheduled


def take_manual_update():
    request = MANUAL_UPDATE.with_name(".manual-update-running.json")
    try:
        MANUAL_UPDATE.replace(request)
    except FileNotFoundError:
        return None
    try:
        tag = read_update_setting(request, 128)
    finally:
        request.unlink(missing_ok=True)
    if not isinstance(tag, str) or not TAG.fullmatch(tag):
        raise ValueError("Invalid requested Ringmeow release.")
    return tag


def scheduled_today(at, now, last_check):
    """Due from the chosen minute until the end of the day, until a check for
    that time has finished. A missed minute (machine off, busy or a call in
    progress) is caught up later the same day. last_check is "DATE TIME" for the
    check that finished; an older date-only record counts for its whole day.
    Choosing a different time after a finished check allows one more check."""
    if at is None or now.strftime("%H:%M") < at:
        return False
    date, _, checked_at = last_check.partition(" ")
    return date != now.date().isoformat() or (checked_at != "" and checked_at != at)


@contextmanager
def update_call_lock():
    # Root owns this persistent inode; the unprivileged bridge holds the same
    # advisory lock for the full ringing/active call lifetime.
    fd = os.open(CALL_LOCK, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    try:
        info = os.fstat(fd)
        if not stat.S_ISREG(info.st_mode) or info.st_uid != 0 or info.st_mode & 0o022:
            raise ValueError("Invalid Ringmeow call/update lock.")
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            yield False
        else:
            try:
                yield True
            finally:
                fcntl.flock(fd, fcntl.LOCK_UN)
    finally:
        os.close(fd)


def due_automatic(at, now):
    last = ROOT / "last-check"
    # Older versions kept a deferral file; the catch-up rule replaces it.
    (ROOT / "automatic-deferred.json").unlink(missing_ok=True)
    last_check = last.read_text().strip() if last.exists() else ""
    return scheduled_today(at, now, last_check)


def finish_automatic(now, at):
    (ROOT / "last-check").write_text(f"{now.date().isoformat()} {at}\n")
    (ROOT / "automatic-deferred.json").unlink(missing_ok=True)


def purge_old_package():
    """Remove what dpkg kept of the replaced "whatssip" package: its
    configuration file and its record. Its purge script deletes
    /var/lib/whatssip, so never run it while that folder exists."""
    try:
        state = run("dpkg-query", "-W", "-f=${db:Status-Abbrev}", "whatssip", capture=True)
    except subprocess.CalledProcessError:
        return
    old_data = Path("/var/lib/whatssip")
    # Only its configuration files are left: "rc", or "ic" after dpkg -i.
    if state[1:2] == "c" and not old_data.exists() and not old_data.is_symlink():
        run("dpkg", "--purge", "whatssip", timeout=300)


def finish_rename():
    """Finish the move from the old "whatssip" package. Its updater may be the
    one that installed this package, and may still be running: it waits for
    the Ringmeow Dashboard, then deletes its transaction. Once it has
    finished, roll back a transaction it left unfinished (as it would have
    done itself), or tidy away what it left behind. Returns False when this
    run must stop here."""
    if not LEGACY_ROOT.exists() and not LEGACY_ROOT.is_symlink():
        return True
    info = os.lstat(LEGACY_ROOT)
    # main() runs only as root, so this means owned by root.
    if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.geteuid() or stat.S_IMODE(info.st_mode) & 0o077:
        raise RuntimeError("The previous updater directory must be private and owned by root.")
    with (LEGACY_ROOT / "update.lock").open("a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            print("The previous updater is still finishing. Trying again later.")
            return False
        pending = LEGACY_ROOT / "pending"
        if pending.exists():
            with update_call_lock() as idle:
                if not idle:
                    print("Ringmeow update recovery deferred while a call is active.")
                    return False
                rollback(pending)
            report("An unfinished update was rolled back.")
            return False
        last = LEGACY_ROOT / "last-check"
        if last.is_file() and not last.is_symlink() and not (ROOT / "last-check").exists():
            shutil.copyfile(last, ROOT / "last-check")
        if LEGACY_SETTINGS.is_symlink():
            LEGACY_SETTINGS.unlink()
        if LEGACY_CALL_LOCK.is_file() and not LEGACY_CALL_LOCK.is_symlink():
            LEGACY_CALL_LOCK.unlink()
        purge_old_package()
        if LEGACY_ROOT.exists():
            shutil.rmtree(LEGACY_ROOT)
    print("Finished moving from WhatsSIP to Ringmeow.")
    return True


def report(message):
    # Never follow a service-owned path when writing status as root.
    try:
        with tempfile.NamedTemporaryFile(dir="/run", delete=False, mode="w") as f:
            f.write(message)
            os.fchmod(f.fileno(), 0o644)
        os.replace(f.name, "/run/ringmeow-update-result")
    except OSError as error:
        print("Could not report update status:", error)


def main():
    # Package scripts see this and leave the running update service alone
    # when dpkg removes or replaces a package on the updater's behalf.
    os.environ["RINGMEOW_UPDATER"] = "1"
    os.environ["WHATSSIP_UPDATER"] = "1"  # read by the old package's scripts
    if os.geteuid() != 0:
        raise RuntimeError("The Debian update service requires administrator privileges.")
    if not ROOT.is_dir() or ROOT.is_symlink():
        raise RuntimeError("The protected updater directory is unavailable.")
    info = ROOT.stat()
    if info.st_uid != 0 or stat.S_IMODE(info.st_mode) != 0o700:
        raise RuntimeError("The updater directory must be private and owned by root.")
    with (ROOT / "update.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        if not finish_rename():
            return
        if TRANSACTION.exists():
            with update_call_lock() as idle:
                if not idle:
                    print("Ringmeow update recovery deferred while a call is active.")
                    return
                rollback()

        try:
            if local_update():
                return
        except Exception:
            upload = SCHEDULE.parent / "local-update"
            report("Local upgrade failed. See the Ringmeow update service journal.")
            if upload.is_dir() and not upload.is_symlink():
                shutil.rmtree(upload)
            raise

        manual_pending = ROOT / "manual-deferred.json"
        fresh_request = MANUAL_UPDATE.exists()
        manual_requested = fresh_request or manual_pending.exists()
        at = None
        now = datetime.now().astimezone()
        if not manual_requested:
            at = configured_time()
            if not due_automatic(at, now):
                return

        # Don't hold the gate during downloads. A call can begin while we
        # verify packages; a second exclusive acquisition before installation
        # closes that race without interrupting the call.
        with update_call_lock() as idle:
            if not idle:
                print("Ringmeow update deferred while a call is active.")
                return

        manual = None
        if manual_requested:
            manual = take_manual_update()
            if manual is not None:
                manual_pending.write_text(json.dumps(manual))
            elif manual_pending.exists():
                manual = json.loads(manual_pending.read_text())
                if not isinstance(manual, str) or not TAG.fullmatch(manual):
                    manual_pending.unlink()
                    raise ValueError("Invalid deferred Ringmeow release.")
            else:
                return

        def finished():
            retry.unlink(missing_ok=True)
            if manual is not None:
                manual_pending.unlink(missing_ok=True)
            else:
                finish_automatic(now, at)

        retry = ROOT / "retry.json"
        failures = 0
        if retry.exists() and not (manual_requested and fresh_request):
            state = json.loads(retry.read_text())
            if state.get("manual") == manual:
                if time.time() < state["after"]:
                    return
                failures = state["failures"]
        try:
            architecture = run("dpkg", "--print-architecture", capture=True).strip()
            if architecture not in ("amd64", "arm64"):
                raise RuntimeError("This Debian architecture has no automatic update package.")
            installed, current = installed_package()
            release = json.loads(download(f"{API}/releases/latest", MAX_METADATA))
            tag = release["tag_name"]
            if release.get("draft") or release.get("prerelease") or not TAG.fullmatch(tag):
                raise RuntimeError("No stable Ringmeow release is available.")
            if manual is not None and manual != tag:
                manual_pending.unlink(missing_ok=True)
                raise RuntimeError("The requested release is no longer the latest stable version. Check for updates again.")
            published = tag.removeprefix("v")
            if subprocess.run(("dpkg", "--compare-versions", published, "le", current), check=False).returncode == 0:
                report(f"Checked {now.strftime('%Y-%m-%d %H:%M %Z')}: Ringmeow {current} is up to date.")
                finished()
                return
            with tempfile.TemporaryDirectory(prefix="download-", dir=ROOT) as temp:
                previous = Path(temp) / "previous.deb"
                find_rollback(previous, current)
                candidate = Path(temp) / "candidate.deb"
                if not download_package(release, candidate):
                    raise RuntimeError("The latest release has no eligible package.")
                dashboard_ready(installed)
                if manual is None and configured_time() != at:
                    return
                with update_call_lock() as idle:
                    if not idle:
                        print("Ringmeow update deferred because a call started during verification.")
                        return
                    apply(candidate, previous)
                report("Verified online upgrade installed.")
                finished()
        except (OSError, RuntimeError, ValueError, KeyError, subprocess.SubprocessError):
            report("Update failed. Check the Ringmeow update service journal before retrying.")
            failures += 1
            if failures >= 4:
                finished()
            else:
                tmp = retry.with_suffix(".tmp")
                tmp.write_text(json.dumps({"manual": manual, "failures": failures,
                                           "after": time.time() + 900 * 2 ** (failures - 1)}))
                tmp.replace(retry)
            raise


if __name__ == "__main__":
    try:
        main()
    except (OSError, RuntimeError, ValueError, KeyError, subprocess.SubprocessError) as error:
        raise SystemExit(f"Ringmeow update stopped: {error}") from None
