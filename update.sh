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
run dc config -q
phase=config
run sh config/init.sh
phase=preflight
target=$(dc config --images victoriametrics | sed -n '/^vm-local:/p')
case "$target" in vm-local:*) ;; *) echo "Unexpected image name $target" >&2; exit 1;; esac
project=$(dc config --format json | sed -n 's/^  "name": "\([^"]*\)",*$/\1/p')
case "$project" in ''|*[!a-zA-Z0-9_-]*) echo "Cannot determine Compose project" >&2; exit 1;; esac
backup=vm-local:previous-$project
candidate=r6-build-$(date -u +%s)-$$
id=$(dc ps -a -q victoriametrics)
healthy=vm-local:healthy-$project
if [ -n "$id" ]; then
  previous=$(docker inspect -f '{{.Image}}' "$id")
  if [ "$(docker inspect -f '{{.State.Running}}' "$id")" = false ] &&
     saved=$(docker image inspect -f '{{.Id}}' "$healthy" 2>/dev/null) &&
     [ "$previous" != "$saved" ]; then
    # A failed deployment may have left a different, stopped candidate behind.
    previous=$saved
    id=
  fi
elif saved=$(docker image inspect -f '{{.Id}}' "$healthy" 2>/dev/null); then
  previous=$saved
fi
if [ -n "$previous" ]; then docker image tag "$previous" "$backup"; fi
restore() {
  if [ -z "$previous" ]; then fallback=no_previous_image; return; fi
  if [ -n "$id" ] && running=$(docker inspect -f '{{.State.Running}}' "$id" 2>/dev/null); then
    if [ "$running" = true ]; then fallback=unchanged
    elif run docker start "$id"; then fallback=restarted
    else fallback=failed; fi
  elif run docker image tag "$backup" "$target" && run dc up -d --no-deps --no-build --wait --wait-timeout 360 victoriametrics; then
    fallback=restored
  else fallback=failed; fi
}
build_candidate() { IMAGE_TAG="$candidate" docker compose -f compose.yaml --progress plain build victoriametrics; }
phase=build
if ! run build_candidate; then restore; exit 1; fi
phase=verify
if ! run docker run --rm --network none "vm-local:$candidate" -version; then restore; exit 1; fi
phase=activate
if ! run docker image tag "vm-local:$candidate" "$target" || ! run dc up -d --no-deps --no-build --wait --wait-timeout 360 victoriametrics; then
  if [ -n "$previous" ]; then docker image tag "$backup" "$target"; fi
  restore
  exit 1
fi
docker image tag "$target" "vm-local:healthy-$project"
docker image rm "vm-local:$candidate" >/dev/null || :
phase=complete
status=success
