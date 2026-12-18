#!/bin/sh
set -eu
# Invoked from a freshly unpacked upstream source tree.
root=$(cd "$(dirname "$0")/.." && pwd)
patch="$root/extensions/integration.patch"
base=v1.158.0
release=$1
case "$release" in
  v1.148.7|v1.148.8|v1.148.9|v1.148.10|v1.148.11)
    patch="$root/extensions/compat/lts.patch"
    git apply --check --verbose "$patch"
    git apply "$patch"
    echo "[OK] stage=patch LTS $1"
    exit 0 ;;
esac
if [ "$1" = "$base" ]; then
  git apply --check --verbose "$patch"
  git apply "$patch"
  echo "[OK] stage=patch verified reference release $base"
  exit 0
fi
echo "[INFO] stage=adapt target=$1 reference=$base"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
curl -fsSL --retry 3 --connect-timeout 20 --max-time 600 "https://codeload.github.com/VictoriaMetrics/VictoriaMetrics/tar.gz/refs/tags/$base" -o "$work/base.tgz"
echo "92be3f8f08b3ac98345cfe3af4bec9e884a6155260c3f239479f3cd1097de0fe  $work/base.tgz" | sha256sum -c -
mkdir "$work/base"
set -- $(awk '/^diff --git /{print substr($3,3)}' "$patch")
[ "$#" -gt 0 ] || exit 1
tar xzf "$work/base.tgz" --strip-components=1 -C "$work/base"
mkdir "$work/patch"
for path do
  mkdir -p "$work/patch/$(dirname "$path")"
  cp "$work/base/$path" "$work/patch/$path"
done
(cd "$work/patch" && git apply --check "$patch" && git apply "$patch")
go run -buildvcs=false "$root/build/adapt.go" "$work/base" "$work/patch" "$PWD" "$@"
case "$release" in
  v1.154.1|v1.155.0|v1.156.0|v1.157.0)
    git apply "$root/extensions/compat/reload.patch" ;;
esac
