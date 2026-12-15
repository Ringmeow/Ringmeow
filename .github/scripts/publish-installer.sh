#!/usr/bin/env bash
# Publish install.sh from the main commit being built ($GITHUB_SHA) to the live
# installer branch served at install.ringmeow.com.
#
# The live branch is replaced only when it holds exactly what an earlier
# publication put there: one install.sh, byte-identical to that file in the
# main commit its subject names, and that commit is part of main's history.
# Anything else means someone changed the live installer by hand, which must
# be reviewed first. main is checked again immediately before the push, and
# the push is a plain fast-forward, so a branch that moves meanwhile is never
# overwritten.
#
# Needs a full clone (fetch-depth: 0). With --check-only nothing is pushed.
set -euo pipefail

check_only=no
[ "${1:-}" = --check-only ] && check_only=yes
source_sha=${GITHUB_SHA:?}

fail() {
  echo "$1" >&2
  exit 1
}

single_file_tree() {
  printf '100644 blob %s\tinstall.sh\n' "$1" | git mktree
}

main_still_has_this_script() {
  git fetch --no-tags --quiet origin +refs/heads/main:refs/remotes/origin/main
  git show refs/remotes/origin/main:install.sh | cmp -s install.sh -
}

if ! main_still_has_this_script; then
  echo 'main has a newer setup script. Its own release run publishes it.'
  exit 0
fi
tree=$(single_file_tree "$(git hash-object -w install.sh)")

parent=()
if git ls-remote --exit-code origin refs/heads/installer >/dev/null; then
  git fetch --no-tags --quiet origin +refs/heads/installer:refs/remotes/origin/installer
  live=$(git rev-parse refs/remotes/origin/installer)
  if [ "$(git rev-parse "$live^{tree}")" = "$tree" ]; then
    echo 'The live setup script is already up to date.'
    exit 0
  fi
  subject=$(git log -1 --format=%s "$live")
  from=${subject#Publish setup script from }
  [[ $subject != "$from" && $from =~ ^[0-9a-f]{40}$ ]] ||
    fail 'The live installer was not published by a release. Review it before replacing it.'
  git merge-base --is-ancestor "$from" refs/remotes/origin/main 2>/dev/null ||
    fail "The live installer names $from, which is not on main. Review it before replacing it."
  expected=$(single_file_tree "$(git rev-parse "$from:install.sh")")
  [ "$(git rev-parse "$live^{tree}")" = "$expected" ] ||
    fail 'The live installer differs from the main commit it names. Review it before replacing it.'
  echo "The live installer matches install.sh from $from."
  parent=(-p "$live")
fi

if [ "$check_only" = yes ]; then
  echo 'Checks passed; nothing pushed.'
  exit 0
fi
git config user.name 'github-actions[bot]'
git config user.email '41898282+github-actions[bot]@users.noreply.github.com'
commit=$(git commit-tree "$tree" "${parent[@]}" -m "Publish setup script from $source_sha")
if ! main_still_has_this_script; then
  echo 'main changed its setup script during publication. Its own release run publishes it.'
  exit 0
fi
git push origin "$commit:refs/heads/installer"
