#!/bin/sh
set -eu

arch=$(dpkg --print-architecture)
case "$arch" in
  amd64|arm64) exec "/usr/lib/ringmeow/$arch/ringmeow" "$@" ;;
  *) printf 'Ringmeow requires Debian amd64 or arm64 (detected %s).\n' "$arch" >&2; exit 1 ;;
esac
