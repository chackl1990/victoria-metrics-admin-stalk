#!/bin/sh
# Compile in a disposable container. Only the candidate directory is writable on the host.
set -eu
cd "$(dirname "$0")/.."
dest=${1:-/out}
[ -d "$dest" ] && [ -z "$(ls -A "$dest")" ] || {
  echo '[ERROR] stage=export expected an empty output directory' >&2
  exit 1
}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
sh build/compile.sh "$tmp"
echo '[INFO] stage=export'
install -m 0755 "$tmp/victoria-metrics" "$dest/victoria-metrics-prod"
install -m 0755 "$tmp/vm-healthcheck-r5" "$dest/vm-healthcheck-r5"
cp -R "$tmp/licenses" "$dest/"
(cd "$dest" && sha256sum victoria-metrics-prod vm-healthcheck-r5 > SHA256SUMS)
