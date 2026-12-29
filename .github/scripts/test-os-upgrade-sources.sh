#!/bin/sh
# The Debian 12 to 13 upgrade (setup menu option 13) changes only Debian's own
# package sources, keeps comments and options, leaves everyone else's sources
# and disabled entries exactly as they are, and can put the originals back.
# An entry is Debian's only if apt's checked Release file says Origin Debian
# and that Release file is signed with Debian's archive key.
# A switch that fails or is interrupted part way puts every file back.
# Runs as root: a private mount namespace puts test files over /etc/apt,
# a stand-in apt-cache over the real one, test package lists signed with a
# test "Debian" key over apt's lists and keyrings, and an empty folder over
# the state.
set -eu
[ "$(id -u)" -eq 0 ] || exec sudo sh "$0" "$@"
script=$(cd "$(dirname "$0")/../.." && pwd)/install.sh
work=$(mktemp -d)
made_state=no
cleanup() {
  rm -rf -- "$work"
  if [ "$made_state" = yes ]; then rmdir /var/lib/ringmeow-os-upgrade; fi
}
trap cleanup EXIT
if [ ! -d /var/lib/ringmeow-os-upgrade ]; then mkdir /var/lib/ringmeow-os-upgrade; made_state=yes; fi
sed -n '/^os_upgrade_helper_text() {/,/^RINGMEOW_OS_UPGRADE_HELPER$/p' "$script" | sed '1,2d;$d' > "$work/helper.sh"
grep -q '^cmd_after_restart()' "$work/helper.sh"

apt="$work/apt"
mkdir -p "$apt/sources.list.d"
cat > "$apt/sources.list" <<'EOF'
# Debian 12, as the installer writes it
deb http://deb.debian.org/debian bookworm main non-free-firmware
deb-src http://deb.debian.org/debian bookworm main non-free-firmware
deb http://security.debian.org/debian-security bookworm-security main non-free-firmware
deb [arch=amd64,arm64] http://ftp.uk.debian.org/debian/ bookworm-updates main contrib # local mirror
#deb http://deb.debian.org/debian bookworm-backports main
deb [signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/debian bookworm stable
EOF
# Fields that go on over more lines, one with a comment in between.
cat > "$apt/sources.list.d/folded.sources" <<'EOF'
Types: deb
URIs:
 http://deb.debian.org/debian
Suites: bookworm
# updates too
 bookworm-updates
	bookworm-backports
Components: main
 non-free-firmware
Signed-By: /usr/share/keyrings/debian-archive-keyring.gpg

Types: deb
URIs: http://deb.debian.org/debian
Suites: bookworm
Components: main
Enabled:
 no

Types: deb
URIs: http://archive.example.org/debian
Suites: bookworm
 bookworm-updates
Components: main extras
EOF
cat > "$apt/sources.list.d/debian.sources" <<'EOF'
Types: deb
URIs: http://deb.debian.org/debian
Suites: bookworm bookworm-updates bookworm-backports
Components: main non-free-firmware
Signed-By: /usr/share/keyrings/debian-archive-keyring.gpg

# Switched off: left alone
Types: deb
URIs: http://deb.debian.org/debian
Suites: bookworm-proposed-updates
Components: main
Enabled: no

Types: deb
URIs: http://archive.example.org/debian
Suites: bookworm
Components: main extras
EOF
printf 'deb [trusted=yes] file:/opt/extra ./\n' > "$apt/sources.list.d/extra.list"
chmod 0640 "$apt/sources.list.d/extra.list"
chmod 0600 "$apt/sources.list"
# Looks like Debian, but its Release file says otherwise: someone else's.
printf 'deb https://vendor.example/debian bookworm main\n' > "$apt/sources.list.d/vendor.list"
# Looks like Debian, but apt has not checked it: left alone.
printf 'deb http://unchecked.example.net/debian bookworm main\n' > "$apt/sources.list.d/unchecked.list"
# Its Release file says Origin Debian, but is not signed with Debian's key.
printf 'deb http://lookalike.example/debian bookworm main\n' > "$apt/sources.list.d/lookalike.list"
cp -a "$apt" "$work/original"

# What apt-cache policy says after apt-get update with these sources.
cat > "$work/apt-cache" <<'EOF'
#!/bin/sh
[ "$1" = policy ] || exit 1
cat <<'POLICY'
Package files:
 100 /var/lib/dpkg/status
     release a=now
 500 http://deb.debian.org/debian bookworm/non-free-firmware amd64 Packages
     release v=12.8,o=Debian,a=stable,n=bookworm,l=Debian,c=non-free-firmware,b=amd64
     origin deb.debian.org
 500 http://deb.debian.org/debian bookworm/main amd64 Packages
     release v=12.8,o=Debian,a=stable,n=bookworm,l=Debian,c=main,b=amd64
     origin deb.debian.org
 500 http://security.debian.org/debian-security bookworm-security/main amd64 Packages
     release v=12,o=Debian,a=stable-security,n=bookworm-security,l=Debian-Security,c=main,b=amd64
     origin security.debian.org
 500 http://ftp.uk.debian.org/debian bookworm-updates/contrib amd64 Packages
     release v=12-updates,o=Debian,a=stable-updates,n=bookworm-updates,l=Debian,c=contrib,b=amd64
     origin ftp.uk.debian.org
 500 http://deb.debian.org/debian bookworm-updates/main amd64 Packages
     release v=12-updates,o=Debian,a=stable-updates,n=bookworm-updates,l=Debian,c=main,b=amd64
     origin deb.debian.org
 100 http://deb.debian.org/debian bookworm-backports/main amd64 Packages
     release o=Debian Backports,a=stable-backports,n=bookworm-backports,l=Debian Backports,c=main,b=amd64
     origin deb.debian.org
 500 https://download.docker.com/linux/debian bookworm/stable amd64 Packages
     release o=Docker,a=bookworm,l=Docker CE,c=stable,b=amd64
     origin download.docker.com
 500 https://vendor.example/debian bookworm/main amd64 Packages
     release o=Vendor,a=stable,n=bookworm,l=Vendor,c=main,b=amd64
     origin vendor.example
 500 http://archive.example.org/debian bookworm/main amd64 Packages
     release o=Example,n=bookworm,c=main,b=amd64
     origin archive.example.org
 500 http://lookalike.example/debian bookworm/main amd64 Packages
     release v=12.8,o=Debian,a=stable,n=bookworm,l=Debian,c=main,b=amd64
     origin lookalike.example
 500 file:/opt/extra ./ Packages
     release c=
Pinned packages:
POLICY
EOF
chmod 0755 "$work/apt-cache"

# apt's downloaded Release files: Debian's signed with the test "Debian" key,
# the lookalike with another key; one Debian suite in the older
# Release + Release.gpg form.
export GNUPGHOME="$work/gnupg"
mkdir -m 0700 "$GNUPGHOME"
gpg --batch --quiet --passphrase '' --quick-gen-key 'Test Debian archive' ed25519 sign never
gpg --batch --quiet --passphrase '' --quick-gen-key 'Someone else' ed25519 sign never
mkdir "$work/keyrings" "$work/lists"
gpg --batch --export 'Test Debian archive' > "$work/keyrings/debian-archive-keyring.gpg"
signed() { # name, key: a clear-signed Release file in the lists folder
  printf 'Origin: Debian\nSuite: test\n' | GNUPGHOME="$work/gnupg" gpg --batch --quiet --yes --local-user "$2" --clearsign > "$work/lists/$1"
}
signed deb.debian.org_debian_dists_bookworm_InRelease 'Test Debian archive'
signed security.debian.org_debian-security_dists_bookworm-security_InRelease 'Test Debian archive'
signed deb.debian.org_debian_dists_bookworm-updates_InRelease 'Test Debian archive'
signed deb.debian.org_debian_dists_bookworm-backports_InRelease 'Test Debian archive'
printf 'Origin: Debian\nSuite: stable-updates\n' > "$work/lists/ftp.uk.debian.org_debian_dists_bookworm-updates_Release"
gpg --batch --quiet --yes --local-user 'Test Debian archive' --detach-sign \
  -o "$work/lists/ftp.uk.debian.org_debian_dists_bookworm-updates_Release.gpg" \
  "$work/lists/ftp.uk.debian.org_debian_dists_bookworm-updates_Release"
signed lookalike.example_debian_dists_bookworm_InRelease 'Someone else'
unset GNUPGHOME

state="$work/state"
mkdir "$state"

# EXTRA: one more mount command, run first inside the namespace.
in_namespace() {
  unshare -m sh -c 'mount --bind "$1" /etc/apt && mount --bind "$2" /usr/bin/apt-cache &&
    mount --bind "$3" /var/lib/ringmeow-os-upgrade &&
    mount --bind "$1/../keyrings" /usr/share/keyrings && mount --bind "$1/../lists" /var/lib/apt/lists &&
    eval "$4" && shift 4 && sh "$@"' \
    sh "$apt" "$work/apt-cache" "$state" "${EXTRA:-:}" "$work/helper.sh" "$@"
}

in_namespace sources list > "$work/list"
cat "$work/list"
test "$(grep -c '^debian	.*	bookworm$' "$work/list")" = 6
grep -q '^debian	/etc/apt/sources.list.d/folded.sources	http://deb.debian.org/debian bookworm bookworm-updates bookworm-backports main non-free-firmware	bookworm$' "$work/list"
grep -q '^other	/etc/apt/sources.list.d/folded.sources	http://archive.example.org/debian bookworm bookworm-updates main extras	current$' "$work/list"
test "$(grep -c folded.sources "$work/list")" = 2
grep -q '^other	/etc/apt/sources.list	https://download.docker.com/linux/debian bookworm stable	current$' "$work/list"
grep -q '^other	/etc/apt/sources.list.d/debian.sources	http://archive.example.org/debian bookworm main extras	current$' "$work/list"
grep -q '^other	/etc/apt/sources.list.d/extra.list	file:/opt/extra ./	current$' "$work/list"
grep -q '^other	/etc/apt/sources.list.d/vendor.list	https://vendor.example/debian bookworm main	current$' "$work/list"
grep -q '^other	/etc/apt/sources.list.d/unchecked.list	http://unchecked.example.net/debian bookworm main	current$' "$work/list"
grep -q '^other	/etc/apt/sources.list.d/lookalike.list	http://lookalike.example/debian bookworm main	current$' "$work/list"
if grep -q 'proposed-updates' "$work/list"; then exit 1; fi
if grep -q 'backports main$' "$work/list"; then exit 1; fi

in_namespace sources switch "$work/backup"
cat > "$work/expected.list" <<'EOF'
# Debian 12, as the installer writes it
deb http://deb.debian.org/debian trixie main non-free-firmware
deb-src http://deb.debian.org/debian trixie main non-free-firmware
deb http://security.debian.org/debian-security trixie-security main non-free-firmware
deb [arch=amd64,arm64] http://ftp.uk.debian.org/debian/ trixie-updates main contrib # local mirror
#deb http://deb.debian.org/debian bookworm-backports main
deb [signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/debian bookworm stable
EOF
diff -u "$work/expected.list" "$apt/sources.list"
sed 's/^Suites: bookworm bookworm-updates bookworm-backports$/Suites: trixie trixie-updates trixie-backports/' \
  "$work/original/sources.list.d/debian.sources" > "$work/expected.sources"
diff -u "$work/expected.sources" "$apt/sources.list.d/debian.sources"
cat > "$work/expected.folded" <<'EOF'
Types: deb
URIs:
 http://deb.debian.org/debian
Suites: trixie trixie-updates trixie-backports
# updates too
Components: main
 non-free-firmware
Signed-By: /usr/share/keyrings/debian-archive-keyring.gpg

Types: deb
URIs: http://deb.debian.org/debian
Suites: bookworm
Components: main
Enabled:
 no

Types: deb
URIs: http://archive.example.org/debian
Suites: bookworm
 bookworm-updates
Components: main extras
EOF
diff -u "$work/expected.folded" "$apt/sources.list.d/folded.sources"
for other in extra.list vendor.list unchecked.list lookalike.list; do
  cmp "$work/original/sources.list.d/$other" "$apt/sources.list.d/$other"
done
test "$(stat -c %a "$apt/sources.list.d/extra.list")" = 640
test -z "$(find "$apt" -name '.*ringmeow-new')"
# The backups are the originals, and only the files that changed.
cmp "$work/original/sources.list" "$work/backup/etc/apt/sources.list"
cmp "$work/original/sources.list.d/debian.sources" "$work/backup/etc/apt/sources.list.d/debian.sources"
test ! -e "$work/backup/etc/apt/sources.list.d/extra.list"
test -s "$work/backup/ringmeow-backup.json"
test ! -e "$work/backup.partial"
# A source file can hold a password: the backup is private, the switched file keeps its mode.
test "$(stat -c %a "$apt/sources.list")" = 600
test "$(stat -c %a "$work/backup")" = 700
test "$(stat -c %a "$work/backup/etc/apt")" = 700
test "$(stat -c %a "$work/backup/etc/apt/sources.list")" = 600
test "$(stat -c %a "$work/backup/etc/apt/sources.list.d/debian.sources")" = 600
# Switching again changes nothing and keeps the first backups.
in_namespace sources switch "$work/backup" > "$work/again"
test ! -s "$work/again"
cmp "$work/original/sources.list" "$work/backup/etc/apt/sources.list"
test "$(in_namespace sources list | grep -c '^debian	.*	bookworm$')" = 0

# The Debian 13 suites the switch chose are checked once their lists are
# read: before then, and when one is signed by someone else, nothing passes.
test -s "$work/new-suites.json"
if in_namespace sources verify "$work/backup"; then exit 1; fi
cp "$work/apt-cache" "$work/apt-cache.bookworm"
python3 - "$work/apt-cache" <<'PY'
import sys
path = sys.argv[1]
text = open(path).read()
extra = ""
for uri, suite, origin in [("http://deb.debian.org/debian", "trixie", "Debian"),
                           ("http://deb.debian.org/debian", "trixie-updates", "Debian"),
                           ("http://deb.debian.org/debian", "trixie-backports", "Debian Backports"),
                           ("http://security.debian.org/debian-security", "trixie-security", "Debian"),
                           ("http://ftp.uk.debian.org/debian", "trixie-updates", "Debian")]:
    extra += f" 500 {uri} {suite}/main amd64 Packages\n     release o={origin},n={suite},c=main,b=amd64\n"
open(path, "w").write(text.replace("Pinned packages:", extra + "Pinned packages:"))
PY
for list in deb.debian.org_debian_dists_trixie_InRelease deb.debian.org_debian_dists_trixie-updates_InRelease \
    deb.debian.org_debian_dists_trixie-backports_InRelease security.debian.org_debian-security_dists_trixie-security_InRelease; do
  signed "$list" 'Test Debian archive'
done
signed ftp.uk.debian.org_debian_dists_trixie-updates_InRelease 'Someone else'
if in_namespace sources verify "$work/backup" 2> "$work/verify"; then exit 1; fi
grep -q 'Not signed by Debian: http://ftp.uk.debian.org/debian/ trixie-updates' "$work/verify"
signed ftp.uk.debian.org_debian_dists_trixie-updates_InRelease 'Test Debian archive'
in_namespace sources verify "$work/backup"
cat "$work/apt-cache.bookworm" > "$work/apt-cache"
rm -f "$work/apt-cache.bookworm" "$work/lists/"*trixie*

# A switched file someone removed since is their change: nothing is put back.
mv "$apt/sources.list" "$work/sources.list.switched"
if in_namespace sources restore "$work/backup" 2> "$work/restore"; then exit 1; fi
grep -q 'sources.list was removed after it was switched, so nothing was put back' "$work/restore"
test ! -e "$apt/sources.list"
mv "$work/sources.list.switched" "$apt/sources.list"

in_namespace sources restore "$work/backup"
diff -r "$work/original" "$apt"
test ! -e "$work/new-suites.json"

# The switch as the upgrade runs it: all or nothing. The second file cannot be
# written (its folder is read-only), so the first is put back too.
if EXTRA='mount --bind -o ro "$1/sources.list.d" /etc/apt/sources.list.d' in_namespace switch-sources; then
  echo 'switch-sources should have failed' >&2
  exit 1
fi
diff -r "$work/original" "$apt"
test -z "$(ls -A "$state")"
# With nothing in the way it switches and leaves the switched mark.
in_namespace switch-sources
test -e "$state/switched"
test ! -e "$state/switching"
grep -q ' trixie ' "$apt/sources.list"
in_namespace recover-sources
diff -r "$work/original" "$apt"
test -z "$(ls -A "$state")"
# Interrupted while the backup was being made: no source file was written
# yet, so putting back changes nothing and clears the half-made backup.
mkdir -p "$state/sources-backup.partial/etc/apt"
: > "$state/sources-backup.partial/etc/apt/sources.list"
touch "$state/switching"
in_namespace recover-sources
diff -r "$work/original" "$apt"
test -z "$(ls -A "$state")"

# A backup without its list (or with a damaged file) is never used: nothing is
# put back, and the marks stay so nothing else runs.
mkdir -p "$state/sources-backup/etc/apt"
: > "$state/sources-backup/etc/apt/sources.list"
touch "$state/switching"
if in_namespace recover-sources; then echo 'an incomplete backup was used' >&2; exit 1; fi
diff -r "$work/original" "$apt"
test -e "$state/switching" && test -d "$state/sources-backup"
rm -rf "$state/sources-backup" "$state/switching"
in_namespace switch-sources
printf 'damaged\n' > "$state/sources-backup/etc/apt/sources.list"
if in_namespace recover-sources; then echo 'a damaged backup was used' >&2; exit 1; fi
grep -q ' trixie ' "$apt/sources.list"
test -e "$state/switching" && test -e "$state/switched"
cp -p "$work/original/sources.list" "$state/sources-backup/etc/apt/sources.list"
in_namespace recover-sources
diff -r "$work/original" "$apt"
test -z "$(ls -A "$state")"

# Interrupted while putting back: the first file is back, the second is not.
# The next run finishes it.
in_namespace switch-sources
cp -p "$work/original/sources.list" "$apt/sources.list"
touch "$state/switching"
grep -q 'Suites: trixie' "$apt/sources.list.d/debian.sources"
in_namespace recover-sources
diff -r "$work/original" "$apt"
test -z "$(ls -A "$state")"

# Putting back fails part way (the second file's folder is read-only): the
# marks and the backup stay, and the next run finishes it.
in_namespace switch-sources
if EXTRA='mount --bind -o ro "$1/sources.list.d" /etc/apt/sources.list.d' in_namespace recover-sources; then
  echo 'recover-sources should have failed' >&2
  exit 1
fi
cmp "$work/original/sources.list" "$apt/sources.list"
grep -q 'Suites: trixie' "$apt/sources.list.d/debian.sources"
test -e "$state/switching" && test -e "$state/switched" && test -d "$state/sources-backup"
in_namespace recover-sources
diff -r "$work/original" "$apt"
test -z "$(ls -A "$state")"
# Interrupted while deleting a backup it had already put back: the renamed
# remains are not mistaken for a restore still owed.
mkdir -p "$state/sources-backup.old/etc/apt"
: > "$state/sources-backup.old/etc/apt/sources.list"
touch "$state/switching" "$state/switched"
in_namespace recover-sources
diff -r "$work/original" "$apt"
test -z "$(ls -A "$state")"

# A file that changes after it was read is not switched (here apt-cache,
# asked while the entries are classified, adds a line to it).
printf '#!/bin/sh\nprintf "# added by someone else\\n" >> /etc/apt/sources.list\nexec %s "$@"\n' "$work/apt-cache" > "$work/apt-cache-change"
chmod 0755 "$work/apt-cache-change"
if EXTRA='mount --bind "$1/../apt-cache-change" /usr/bin/apt-cache' in_namespace switch-sources; then
  echo 'a file that changed was switched' >&2
  exit 1
fi
grep -q '^# added by someone else$' "$apt/sources.list"
if grep -q ' trixie' "$apt/sources.list" "$apt/sources.list.d/debian.sources"; then exit 1; fi
test -z "$(ls -A "$state")"
cp -p "$work/original/sources.list" "$apt/sources.list"
diff -r "$work/original" "$apt"

# Changed by someone else after the switch: never overwritten by putting back.
in_namespace switch-sources
printf '# added after the switch\n' >> "$apt/sources.list"
if in_namespace recover-sources; then echo 'a changed file was overwritten' >&2; exit 1; fi
grep -q '^# added after the switch$' "$apt/sources.list"
test -e "$state/switching" && test -d "$state/sources-backup"
cp -p "$state/sources-backup/etc/apt/sources.list" "$apt/sources.list"
in_namespace recover-sources
diff -r "$work/original" "$apt"
test -z "$(ls -A "$state")"

# Extra access rules (an ACL) go with the file, there and back (they were a
# reason to stop before). Set as setfacl would: user 1234 may read it.
acl() { python3 - "$@" <<'EOF'
import os, struct, sys
name = "system.posix_acl_access"
if sys.argv[1] == "set":
    entries = [(1, 6, 0xffffffff), (2, 4, 1234), (4, 0, 0xffffffff), (16, 4, 0xffffffff), (32, 0, 0xffffffff)]
    os.setxattr(sys.argv[2], name, struct.pack("<I", 2) + b"".join(struct.pack("<HHI", *e) for e in entries))
else:
    print(os.getxattr(sys.argv[2], name).hex() if name in os.listxattr(sys.argv[2]) else "none")
EOF
}
if acl set "$apt/sources.list" 2>/dev/null; then
  rules=$(acl get "$apt/sources.list"); mode=$(stat -c %a "$apt/sources.list")
  in_namespace switch-sources
  grep -q ' trixie' "$apt/sources.list"
  test "$(acl get "$apt/sources.list") $(stat -c %a "$apt/sources.list")" = "$rules $mode"
  test "$(acl get "$apt/sources.list.d/debian.sources")" = none
  in_namespace recover-sources
  test "$(acl get "$apt/sources.list") $(stat -c %a "$apt/sources.list")" = "$rules $mode"
  cmp "$work/original/sources.list" "$apt/sources.list"
  rm "$apt/sources.list"; cp -p "$work/original/sources.list" "$apt/sources.list"
else
  echo 'This file system has no access rules (ACLs); not tested.'
fi

# A source that is a link belongs to whoever looks after the file it leads to.
mv "$apt/sources.list" "$apt/managed-sources"; ln -s managed-sources "$apt/sources.list"
if in_namespace switch-sources; then echo 'a link was replaced by a file' >&2; exit 1; fi
test -L "$apt/sources.list"
if grep -rq ' trixie' "$apt"; then echo 'switched part of the sources' >&2; exit 1; fi
test -z "$(ls -A "$state")"
rm "$apt/sources.list"; mv "$apt/managed-sources" "$apt/sources.list"
# Turned into a link after the switch: not ours to put back either.
in_namespace switch-sources
mv "$apt/sources.list" "$apt/managed-sources"; ln -s managed-sources "$apt/sources.list"
if in_namespace recover-sources; then echo 'a link was replaced when putting back' >&2; exit 1; fi
test -L "$apt/sources.list"
rm "$apt/sources.list"; mv "$apt/managed-sources" "$apt/sources.list"
in_namespace recover-sources
diff -r "$work/original" "$apt"
test -z "$(ls -A "$state")"

# The folder of the backup lets another user read whatever is made in it (a
# default access rule): the backup is for root alone all the same, since it can
# hold the password of a source (CodeRabbit, PR #34).
mkdir -m 0700 "$work/shared"
if python3 - "$work/shared" 2>/dev/null <<'EOF'
import os, struct, sys
entries = [(1, 7, 0xffffffff), (2, 5, 1234), (4, 5, 0xffffffff), (16, 5, 0xffffffff), (32, 0, 0xffffffff)]
os.setxattr(sys.argv[1], "system.posix_acl_default", struct.pack("<I", 2) + b"".join(struct.pack("<HHI", *e) for e in entries))
EOF
then
  mkdir "$work/shared/plain"
  test "$(stat -c %a "$work/shared/plain")" = 750 # what the rule does by itself
  in_namespace sources switch "$work/shared/backup" > /dev/null
  test -s "$work/shared/backup/ringmeow-backup.json"
  test -z "$(find "$work/shared/backup" -type d ! -perm 700 -o -type f ! -perm 600)"
  in_namespace sources restore "$work/shared/backup" > /dev/null
  diff -r "$work/original" "$apt"
else
  echo 'This file system has no default access rules (ACLs); not tested.'
fi

echo 'OS upgrade package sources: only checked Debian entries switched, everything else untouched; failed or interrupted switches and roll-backs finished; incomplete or damaged backups never used.'
