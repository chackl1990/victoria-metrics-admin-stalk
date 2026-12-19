#!/bin/sh
# The host owns the lifecycle. Neither the builder nor the server gets a Docker socket.
set -eu
cd "$(dirname "$0")"
umask 077
state=.vm-update
mkdir -p "$state"
mkdir "$state/lock" 2>/dev/null || { echo "Update locked. Check $state/lock before retrying." >&2; exit 1; }
log="$state/$(date -u +%Y%m%dT%H%M%SZ)-$$.log"
: >"$log"
phase=preflight
status=failed
fallback=none
previous=
release=
finish() {
  code=$?
  trap - EXIT
  set +e
  printf '%s\n' "[RESULT] status=$status phase=$phase fallback=$fallback exit=$code" | tee -a "$log"
  # Only controlled scalar values are included. Keep arbitrary diagnostics in the referenced log.
  release=$(awk '/\[INFO\] VictoriaMetrics Community v[0-9]+\.[0-9]+\.[0-9]+$/{v=$NF} END{print v}' "$log")
  failed=$(awk '/\[ERROR\] stage=/{for(i=1;i<=NF;i++) if ($i ~ /^stage=[a-z_-]+$/){print substr($i,7);exit}}' "$log")
  printf '{"timestamp":"%s","status":"%s","phase":"%s","failed_stage":"%s","release":"%s","exit_code":%d,"fallback":"%s","log":"%s"}\n' \
   "$(date -u +%FT%TZ)" "$status" "$phase" "$failed" "$release" "$code" "$fallback" "$log" > "$state/status.tmp" &&
    mv "$state/status.tmp" "$state/status.json"
  rmdir "$state/lock"
  exit "$code"
}
trap finish EXIT
trap 'exit 130' INT TERM
dc() { docker compose -f compose.yaml "$@"; }
# Stream output and preserve the original command's status on Alpine and POSIX sh.
run() {
  echo "[INFO] phase=$phase" | tee -a "$log"
  rm -f "$state/exit"
  (set +e; "$@"; printf '%s\n' "$?" >"$state/exit") 2>&1 | tee -a "$log"
  [ -f "$state/exit" ] && [ "$(cat "$state/exit")" = 0 ]
}
run dc --profile build config -q
phase=config
run sh config/init.sh
phase=preflight
project=$(dc config --format json | sed -n 's/^  "name": "\([^"]*\)",*$/\1/p')
case "$project" in ''|*[!a-zA-Z0-9_-]*) echo "Cannot determine Compose project" >&2; exit 1;; esac
mkdir -p bin
slot=$(mktemp -d bin/release-XXXXXXXX)
export VM_CANDIDATE=${slot#bin/}
id=$(dc ps -a -q victoriametrics)
previous=$(readlink bin/current || :)
case "$previous" in
  '') [ ! -e bin/current ] || { echo 'bin/current must be a managed symlink' >&2; exit 1; } ;;
  release-*|legacy-*) [ -x "bin/$previous/victoria-metrics-prod" ] || exit 1 ;;
  *) echo 'Unexpected bin/current target' >&2; exit 1 ;;
esac
backup=vm-local:previous-$project
healthy=vm-local:healthy-$project
activate() {
  policy=settings.yml
  if [ "$2" != "$VM_CANDIDATE" ] && [ ! -f "bin/$2/settings-v6" ]; then
    policy=downsampling.yml
  fi
  VM_POLICY_FILE="$policy" VM_RUNTIME_IMAGE="$1" VM_SLOT="$2" docker compose -f compose.yaml up -d \
    --no-deps --force-recreate --no-build --pull never --wait --wait-timeout 360 victoriametrics
}
link_slot() {
  ln -s "$1" "bin/.$2-$$" && mv -Tf "bin/.$2-$$" "bin/$2"
}
restore() {
  if [ -n "$id" ] && running=$(docker inspect -f '{{.State.Running}}' "$id" 2>/dev/null); then
    if [ "$running" = true ]; then fallback=unchanged
    elif run docker start "$id"; then fallback=restarted
    else fallback=failed; fi
  elif [ -n "$previous" ]; then
    if run activate "$backup" "$previous"; then fallback=restored
    else fallback=failed; fi
  else fallback=no_previous_image; fi
}
# Preserve the image together with its matching binary. Stopped failed candidates
# must not replace the last successful pair.
if [ -n "$id" ]; then
  old_image=$(docker inspect -f '{{.Image}}' "$id")
  if [ -n "$previous" ] && [ "$(docker inspect -f '{{.State.Running}}' "$id")" = false ] &&
     saved=$(docker image inspect -f '{{.Id}}' "$healthy" 2>/dev/null) && [ "$saved" != "$old_image" ]; then
    old_image=$saved
    id=
  fi
  run docker image tag "$old_image" "$backup"
elif [ -n "$previous" ]; then
  run docker image tag "$healthy" "$backup"
fi

phase=builder-image
if ! run dc --profile build --progress plain build --pull builder; then restore; exit 1; fi
phase=compile
if ! run dc --profile build run --rm -T --no-deps builder; then restore; exit 1; fi
phase=verify
verify_files() {
  (cd "$slot" && sha256sum -c SHA256SUMS && [ -x victoria-metrics-prod ] && [ -x vm-healthcheck-r5 ])
}
if ! run verify_files; then restore; exit 1; fi
release=$(head -n 1 "$slot/licenses/upstream.txt")
if ! printf '%s\n' "$release" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$'; then
  echo '[ERROR] stage=verify missing release tag' | tee -a "$log"; restore; exit 1
fi
runtime=victoriametrics/victoria-metrics:$release
phase=runtime-pull
if ! run docker pull "$runtime"; then restore; exit 1; fi
phase=runtime-check
# No production storage, ports or monitoring endpoint are attached here.
validate() {
  path="$PWD/$slot"
  cid=$(docker run -d --network none --user 0:0 --pull never \
    --mount "type=bind,src=$path/victoria-metrics-prod,dst=/victoria-metrics-prod,readonly" \
    --mount "type=bind,src=$path/vm-healthcheck-r5,dst=/vm-healthcheck-r5,readonly" \
    --mount "type=bind,src=$PWD/config,dst=/config,readonly" \
    --entrypoint /victoria-metrics-prod "$runtime" \
    -storageDataPath=/tmp/vm-check -httpListenAddr=127.0.0.1:8428 \
    -local.downsamplingConfig=/config/settings.yml -local.visibilityInterval=500ms \
    -retentionPeriod=5y -memory.allowedBytes=128MB) || return 1
  trap 'docker rm -f "$cid" >/dev/null 2>&1 || :' EXIT
  i=0
  until docker exec "$cid" /vm-healthcheck-r5; do
    i=$((i+1))
    if [ "$i" -ge 30 ] || [ "$(docker inspect -f '{{.State.Running}}' "$cid")" != true ]; then
      docker logs --tail 40 "$cid" >&2
      echo '[ERROR] stage=runtime-check check the policy and executable mount permissions' >&2
      return 1
    fi
    sleep 1
  done
  docker rm -f "$cid" >/dev/null || return 1
  trap - EXIT
}
if ! run validate; then restore; exit 1; fi
# On the first transition from the self-contained AdminStalk container, keep
# copies of its executables before Compose removes that container.
if [ -n "$id" ] && [ -z "$previous" ]; then
  phase=preserve
  legacy=$(mktemp -d bin/legacy-XXXXXXXX)
  if ! run docker cp "$id:/victoria-metrics" "$legacy/victoria-metrics-prod" ||
     ! run docker cp "$id:/vm-healthcheck-r5" "$legacy/vm-healthcheck-r5"; then
    restore; exit 1
  fi
  previous=${legacy#bin/}
  run docker image tag "$backup" "$healthy"
  link_slot "$previous" current
fi
: > "$slot/settings-v6"
phase=activate
if ! run activate "$runtime" "$VM_CANDIDATE"; then restore; exit 1; fi
phase=record
if [ -n "$previous" ]; then link_slot "$previous" previous; fi
link_slot "$VM_CANDIDATE" current
run docker image tag "$runtime" "$healthy"
phase=complete
status=success
