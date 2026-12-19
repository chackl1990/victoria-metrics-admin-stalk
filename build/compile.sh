#!/bin/sh
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
out=${1:?Please specify an empty output directory}
mkdir -p "$out"
out=$(cd "$out" && pwd)
work=$(mktemp -d)
stage=resolve
finish() {
  result=$?
  if [ "$result" -ne 0 ]; then
    echo "[ERROR] stage=$stage release=${version:-unknown} exit=$result" >&2
  fi
  rm -rf "$work"
}
trap finish EXIT
cd "$work"
version=${VM_VERSION:-latest}
if [ "$version" = latest ]; then
  curl -fsSL --retry 3 --connect-timeout 20 --max-time 120 \
    https://api.github.com/repos/VictoriaMetrics/VictoriaMetrics/releases/latest -o release.json
  version=$(sed -nE 's/^.*"tag_name":[[:space:]]*"(v[0-9]+\.[0-9]+\.[0-9]+)".*/\1/p' release.json | head -n 1)
fi
if ! printf '%s' "$version" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$' || [ "$(printf '%s' "$version"|wc -l)" -ne 0 ]; then
  echo "Invalid version. Set VM_VERSION to latest or vX.Y.Z." >&2; exit 1
fi
echo "[INFO] VictoriaMetrics Community $version"
stage=download
curl -fsSL --retry 3 --connect-timeout 30 --max-time 600 \
  "https://codeload.github.com/VictoriaMetrics/VictoriaMetrics/tar.gz/refs/tags/$version" -o source.tgz
stage=checksum
expected=${VM_SHA256:-}
if [ -z "$expected" ]; then
  expected=$(awk -v v="$version" '$2 == v {print $1; exit}' "$root/build/known-releases.sha256")
fi
actual=$(sha256sum source.tgz | cut -d' ' -f1)
echo "SHA256 $actual"
if [ -n "$expected" ] && [ "$expected" != "$actual" ]; then
  echo "SHA256 mismatch for $version" >&2; exit 1
fi
if [ -z "$expected" ]; then echo "[WARN] No pinned checksum for $version. Set VM_SHA256 to verify the archive." >&2; fi
stage=extract
mkdir src
tar xzf source.tgz -C src --strip-components=1
cd src
export CGO_ENABLED=0
# The older multi-stage Dockerfile copies only the compiler scripts.
# Its next stage needs an unmodified binary from the same source archive.
if [ ! -f "$root/build/export.sh" ]; then
  stage=upstream-compile
  echo "[INFO] stage=$stage building unmodified VictoriaMetrics $version"
  go build -mod=vendor -buildvcs=false -trimpath -ldflags="-s -w" \
    -o "$out/upstream" ./app/victoria-metrics
  "$out/upstream" -version
  mkdir -p "$out/data" "$out/tmp"
fi
stage=integration
sh "$root/build/integrate.sh" "$version"
stage=extension-copy
for f in "$root"/extensions/lib/storage/*.go "$root"/extensions/app/vmselect/prometheus/*.go; do
  dest=${f#"$root"/extensions/}
  if [ -e "$dest" ]; then echo "Upstream file already exists: $dest" >&2; exit 1; fi
  cp "$f" "$dest"
done
stage=deadline-adapter
case "$version" in
  v1.148.7|v1.148.8|v1.148.9|v1.148.10|v1.148.11)
    git apply "$root/extensions/compat/deadline.patch" ;;
esac
stage=index-adapter
if grep -Fq 'func (db *indexDB) searchMetricName(dst []byte, metricID uint64, noCache bool)' lib/storage/index_db.go; then
  echo "[INFO] stage=index-adapter using legacy metric lookup"
  sed -i '/func .*makeRetentionDeadlineFunc(/,/^}/s/, date, metricID/, metricID/g' lib/storage/storage.go
  sed -i '/func .*localJob) method(/,/^}/{ /date := uint64/d; s/, date, id/, id/g; }' lib/storage/admin_worker.go
fi
go version
stage=compile
go build -mod=vendor -buildvcs=false -trimpath \
  -ldflags="-s -w -X github.com/VictoriaMetrics/VictoriaMetrics/lib/buildinfo.Version=vm-local-$version-r6" \
  -o "$out/victoria-metrics" ./app/victoria-metrics
"$out/victoria-metrics" -version
mkdir -p "$out/licenses"
cp LICENSE "$out/licenses/LICENSE-upstream"
cp "$root"/LICENSE "$root"/ATTRIBUTION.txt "$out/licenses/"
cp "$(go env GOROOT)/LICENSE" "$out/licenses/LICENSE-Go"
find vendor -type f \( -iname 'license*' -o -iname 'notice*' -o -iname 'copying*' \) -print | sort | while read -r file; do
  printf '\n\n%s\n' "$file"; cat "$file"
done > "$out/licenses/ThirdParty.txt"
printf '%s\n%s\n' "$version" "$actual" > "$out/licenses/upstream.txt"
stage=healthcheck
go build -buildvcs=false -trimpath -ldflags="-s -w" -o "$out/vm-healthcheck-r5" "$root/build/healthcheck.go"
chmod 0755 "$out/vm-healthcheck-r5"
