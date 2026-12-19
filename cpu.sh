#!/bin/sh
# Read process and cgroup counters over one interval on a Linux Docker host.
set -eu
cd "$(dirname "$0")"
export LC_ALL=C
interval=${1:-60}
case "$interval" in ''|*[!0-9]*) echo "Usage: $0 [seconds]" >&2; exit 1 ;; esac
[ "$interval" -gt 0 ] || exit 1
id=$(docker compose -f compose.yaml ps -q victoriametrics)
[ -n "$id" ] || { echo 'VictoriaMetrics is not running' >&2; exit 1; }
pid=$(docker inspect -f '{{.State.Pid}}' "$id")
group=$(awk -F: '$1=="0" {print $3}' "/proc/$pid/cgroup")
stat="/sys/fs/cgroup$group/cpu.stat"
if [ -z "$group" ] || [ "$group" = / ] || [ ! -r "$stat" ]; then
  echo 'Run on the local Linux Docker host with readable cgroup v2 counters.' >&2
  exit 1
fi
if [ -z "${VM_METRICS_URL:-}" ]; then
  port=$(docker port "$id" 8428/tcp | head -1)
  case "$port" in
    0.0.0.0:*) port=127.0.0.1:${port##*:} ;;
    '') echo 'Set VM_METRICS_URL to the full /metrics URL' >&2; exit 1 ;;
  esac
  VM_METRICS_URL="http://$port/metrics"
fi
sample() {
  data=$(curl --noproxy '*' -fsS --max-time 10 "$VM_METRICS_URL")
  printf '%s\n' "$data" | awk '
    $1=="process_cpu_seconds_total" {cpu=$2}
    $1=="process_start_time_seconds" {start=$2}
    $1=="process_cpu_cores_available" {cores=$2}
    $1=="usage_usec" {used=$2}
    END {
      if (cpu=="" || start=="" || cores<=0 || used=="") exit 1
      print cpu, start, cores, used
    }' - "$stat"
  cut -d" " -f1 /proc/uptime
}
docker top "$id"
echo "Sampling for $interval seconds..."
a=$(sample)
sleep "$interval"
b=$(sample)
[ "$(docker inspect -f '{{.State.Pid}}' "$id")" = "$pid" ] || exit 1
printf '%s\n%s\n' "$a" "$b" | awk '
  NR==1 {p=$1; start=$2; cores=$3; c=$4}
  NR==2 {t=$1}
  NR==3 {if ($2!=start || $3!=cores || $1<p || $4<c) exit 1; p=$1-p; c=($4-c)/1000000}
  NR==4 {
    dt=$1-t
    if (dt<=0) exit 1
    printf "One core = 100%%  |  VM %.2f%%  |  container %.2f%%  |  delta %+.2f percentage points\n",100*p/dt,100*c/dt,100*(c-p)/dt
    printf "All %d cores = 100%%  |  VM %.2f%%  |  container %.2f%%\n",cores,100*p/dt/cores,100*c/dt/cores
  }'
