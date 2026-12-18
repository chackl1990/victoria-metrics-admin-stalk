#!/bin/sh
# Shared by the host wrapper and the one-shot Compose service.
set -eu
cd "$(dirname "$0")"
file=downsampling.yml
if [ -L "$file" ]; then
  echo "Refusing a symbolic link at config/$file" >&2
  exit 1
fi
if [ -f "$file" ]; then exit 0; fi
if [ -e "$file" ]; then echo "Expected a regular file at config/$file" >&2; exit 1; fi
umask 077
tmp=$(mktemp .downsampling.XXXXXX)
trap 'rm -f "$tmp"' EXIT
cat downsampling.example.yml >"$tmp"
# Publish only the complete file. A simultaneous creator always wins.
if ln "$tmp" "$file" && [ -f "$file" ] && [ ! -L "$file" ]; then
  echo "[INFO] Created config/$file from downsampling.example.yml"
elif [ ! -f "$file" ] || [ -L "$file" ]; then
  echo "Cannot create config/$file" >&2
  exit 1
fi
