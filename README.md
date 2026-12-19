# VictoriaMetrics AdminStalk

AdminStalk builds a single-node VictoriaMetrics Community server from source. It adds age-based downsampling, retention by series, live rules from a monitoring server and deletion within a time range. A disposable Go container builds the executable. The official VictoriaMetrics runtime image runs that executable from a read-only host mount. Only the server stays running.

**Keep a separate, restorable backup.** Aggregation replaces original samples. Retention and deletion remove data permanently. Changing a rule or switching images cannot reconstruct discarded values. Use only one writer per data directory.

## Start the server

Use a local Linux Docker Engine with BuildKit, Docker Compose v2 with `--wait` support, Git, sha256sum and a POSIX shell. The project filesystem must allow executable mounts, hard links and symlinks. The build downloads a Go image and Community source archives. No host Go installation is required.

```sh
git clone https://github.com/chackl1990/victoria-metrics-admin-stalk.git
cd victoria-metrics-admin-stalk
cp -n .env.example .env
mkdir -p ./victoria-metrics-data
sh config/init.sh
```

Before starting, review [.env.example](.env.example), [compose.yaml](compose.yaml) and the local policy in `config/downsampling.yml`. For an existing installation, set `VM_DATA` to the actual directory containing `data`, `indexdb` and `metadata`. Compose requires the directory to exist. An empty directory starts an empty database.

The database runs as **UID/GID 0:0** and publishes ports on **all IPv4 interfaces**. Set `VM_BIND=127.0.0.1` for host-only access. Restrict ingestion and administrative endpoints to trusted callers. The supplied configuration has no authentication.

```sh
docker compose config -q
./update.sh
docker compose ps
curl -fsS http://127.0.0.1:8428/health
```

Open [VMUI](http://127.0.0.1:8428/vmui/) on the Docker host. Commands below assume the default HTTP port. Use the configured host address and port if different.

## Configuration

| Setting | Default | Purpose |
| --- | --- | --- |
| `VM_DATA` | `./victoria-metrics-data` | Writable host directory mounted at `/data` |
| `VM_CONTAINER` | `victoria-metrics` | Container name |
| `VM_BIND`, `VM_PORT` | `0.0.0.0`, `8428` | HTTP API, UI and Prometheus endpoints |
| `VM_INFLUX_PORT` | `8089` | Influx line protocol over TCP and UDP |
| `VM_GRAPHITE_PORT`, `VM_OPENTSDB_PORT` | `2003`, `4242` | Port mappings only. Enable the corresponding listeners in Compose if needed. |
| `VM_VERSION` | `latest` | Resolve the stable Community tag at build time or pin a tag such as `v1.158.0` |
| `VM_SHA256` | empty | Optional source archive checksum for a pinned tag |
| `GO_IMAGE` | `golang:1.27-bookworm` | Builder image |
| `VM_BUILD_CPUS` | `2` | Positive integer CPU limit for compilation only |
| `VM_RULES_URL` | empty | Internal HTTP or HTTPS endpoint. Empty selects local YAML only. |
| `VM_RULES_INTERVAL` | `15m` | Configuration refresh interval from `1m` to `24h` |

Compose sets a 16 GB memory limit, a 12 GB reservation, automatic restart and a five-minute stop grace period. The visibility interval is 500 ms and the query latency offset is zero. The five-minute in-memory flush interval reduces write frequency. Memory pressure and shutdown can trigger earlier writes. A crash can lose buffered samples even on a UPS.

## Downsampling and retention

Both `./update.sh` and a subsequent `docker compose up` create `config/downsampling.yml` from the example when the file is absent. Run `sh config/init.sh` before first startup to customize it in advance. A regular file is never overwritten, even if it is empty or invalid. Keep an independent backup of your local policy. Git ignores it and the image excludes it.

The wrapper initializes the file on the host. Direct Compose startup uses a one-shot BusyBox container with write access to `./config` and no network. The database mounts the directory read-only. When Compose creates the file as root, edit it with appropriate permissions. Restarting an existing container does not rerun initialization.

[config/downsampling.example.yml](config/downsampling.example.yml) is a separate, annotated template with real Prometheus metric names and labels. Copy individual rules into the active file to preserve site-specific selectors. Exposing `/metrics` does not automatically ingest those series.

| Series or age | Stored resolution |
| --- | --- |
| Conntrack and Ruby GC selectors in the policy | Original samples for seven days, then expiry |
| Other series under 30 days | Original samples |
| From 30 days until 400 days | One value per observed minute |
| From 400 days until global expiry | One value per observed five-minute interval |

Global retention is `--retentionPeriod=5y` in Compose. YAML schema 5 requires two ascending age tiers, a nonempty `expire_without_sampling` list, maintenance limits and `fallback: last`. Each local short retention must be shorter than the first age threshold. The shortest matching local expiry wins.

```yaml
rules:
  - name: resident-memory
    match: 'process_resident_memory_bytes'
    primary: avg
  - name: influx-writes
    match: 'vm_http_requests_total{path="/influx/write",protocol="influx"}'
    primary: last
```

- **avg** computes the arithmetic mean of observed values. Use it for gauges such as memory, power and CPU load. Five-minute averages give equal weight to observed minute values. Missing minutes contribute nothing.
- **last** preserves the final observed value and its sign. Use it for cumulative energy, byte counters, states, histogram buckets and unknown sensors. Resets inside a bucket can disappear.
- Buckets align to UTC and retain the final actual timestamp. Rules select individual series. They never combine different label sets. Put specific rules first. Unmatched series use `last`.

A single background worker processes eligible groups of parts, including existing history. It prioritizes short retention. The default targets are 8 MiB/s read, 2 MiB/s write, 15% active time and a 15% free disk reserve. A group can span an entire month. Normal merges and ingestion also use disk and CPU. Queries can reflect the policy before physical compaction completes.

### Maintenance schedule

The worker checks for short retention and downsampling work at startup. The following settings belong in the existing `maintenance` section of `config/downsampling.yml`.

```yaml
maintenance:
  read_mib_s: 8
  write_mib_s: 2
  work_percent: 15
  free_percent: 15
  check_interval_seconds: 3600
  pause_seconds: 30
```

- **Empty queue** — `check_interval_seconds` defaults to 3600. The worker waits one hour before scanning again. Newly eligible data can wait until that scan.
- **Pending jobs** — `pause_seconds` defaults to 30. The worker waits this long before starting work found at startup, between jobs and before retrying deferred work. If an idle scan finds work, the first job can start immediately. After the last job the hourly interval applies again.

Both fields are optional integers from 1 to 86400 seconds. Existing policies keep their explicit values. Reloading a timing change accounts for time already spent waiting. Routine API refreshes do not restart the countdown. The schedule controls only this background worker. Manual range deletion, normal storage merges, data flushing and the monitoring API refresh interval are independent.

### CPU and memory use

With the default 500 ms visibility interval, an idle partition waits for a write. Writes share the next flush boundary. The five-minute disk flush setting is independent. In-memory merges skip per-series retention lookups when all samples are newer than the shortest configured retention. Disk merges still record expiry information.

The worker scans part headers and sorts only partitions that might advance to another resolution. It reuses buffers and a pacing timer. Historical queries compact sorted samples in place. Each large rule set has a bounded index of up to 256 metric names. It stores candidate rule positions only. The server checks label values and rule order for every decision.

## Monitoring rules and reload

The server reads the local YAML first and optionally fetches a complete JSON document by unauthenticated GET at startup and on each refresh. See the [API contract](docs/monitoring-api.md) and [JSON response](docs/rules.example.json).

**The first matching API rule wins over the entire local rule**, including retention. Put seven-day exceptions before broader API selectors. If no API selector matches, local rules apply. An empty JSON rules array deliberately clears remote rules. On download or validation failure the server keeps the last valid document for that URL indefinitely, including across restarts. Without a cached document it uses YAML alone.

```dotenv
VM_RULES_URL=http://monitoring:8080/api/v1/downsampling
VM_RULES_INTERVAL=15m
```

The server compares file and response contents on each refresh. Unchanged YAML and JSON reuse the compiled rules. The server still contacts the monitoring endpoint at each interval and avoids rewriting an intact cache for unchanged rules.

Use a URL reachable from inside the container. Protect this endpoint because a changed response can delete history. Recreate the service after changing environment variables. YAML and JSON edits take effect on the next refresh or via a manual reload.

```sh
curl -fsS -X POST http://127.0.0.1:8428/api/v1/admin/downsampling/reload
curl -fsS http://127.0.0.1:8428/metrics | grep '^vm_local_'
```

Inspect `source`, `degraded` and `api_rules` in the response. A job already running finishes with its original policy. Reloading does not guarantee recomputation of completed groups.

## Monitor the backlog

| Metric | Interpretation |
| --- | --- |
| `vm_local_maintenance_pending_jobs` | Eligible jobs at the last scan |
| `vm_local_maintenance_active` | 1 while a job runs |
| `vm_local_maintenance_pending_partitions` | Months containing eligible work |
| `vm_local_maintenance_pending_bytes` | Estimated compressed input bytes |
| `vm_local_maintenance_jobs_total` | Completed jobs since startup |
| `vm_local_maintenance_errors_total` | Background failures since startup |
| `vm_local_maintenance_progress_percent` | Completed jobs divided by completed plus pending jobs, expressed as a percentage |
| `vm_local_downsampling_api_up` | 1 after successful API validation, 0 when disabled or unavailable |
| `vm_local_downsampling_cache_active` | 1 when using cached remote rules during an outage |

Check both pending and active values. Queue estimates refresh at startup, after jobs and at each idle scan. They can be up to one idle interval old. An empty queue shows 100% even when zero jobs have run. New work can reduce this percentage. See the [metric reference](docs/monitoring-api.md) for all counters.

## Delete a time range

Use the [preview and deletion procedure](DELETE.md) before calling `POST /api/v1/admin/tsdb/delete_series`. Supply `match[]` and both `start` and `end`. Bounds are inclusive to the millisecond. **Omitting both bounds deletes entire matching series.** A bounded request commits across the affected monthly partitions on this server. Later writes can repopulate the range. After a crash, let the same build complete journal recovery before changing binaries.

## Build and start

Run `./update.sh` for the first installation and every new build. Plain `docker compose up` requires existing binaries. Keep the same Compose project directory and project name. Back up the data and the local policy before activation.

1. The host initializes the local policy and builds the [builder image](Dockerfile). The builder profile is excluded from normal startup.
2. Compose runs the builder once with `--rm`. It receives an empty output directory and a named Go cache. It has no production storage, Docker socket or production policy. The [compiler](build/compile.sh) verifies [known digests](build/known-releases.sha256) and warns when a tag has no configured checksum. The [exporter](build/export.sh) writes the two executables, checksums and licenses to a new directory under `bin/`. Compose removes the container before the wrapper starts the official image.
3. The wrapper verifies the files and pulls `victoriametrics/victoria-metrics` at the resolved source tag. It starts the mounted executable with the local policy in an isolated container without networking, published ports or production data. It removes this container after checking health.
4. Compose starts the official image with the new files mounted read-only at `/victoria-metrics-prod` and `/vm-healthcheck-r5`. The process uses `-storageDataPath=/data`. The image name identifies the runtime, while the actual executable contains the AdminStalk changes.
5. The wrapper records the healthy release under `bin/current` and preserves the prior pair under `bin/previous` when available. Keep these links and their targets. Old and failed release directories can accumulate. Check live mounts before removing any unused directories.

The wrapper uses version-specific mounts. Use `docker compose stop victoriametrics` and `docker compose start victoriametrics` to preserve the running configuration across a planned stop. A direct `docker compose up` uses `bin/current` and the configured image tag, which defaults to `latest`. Use the wrapper to keep the runtime matched to its source release.

## Health and recovery

Compose polls `/health` every 30 seconds with a five-second timeout, three retries and a five-minute start period. The small probe uses a direct HTTP request to the loopback address with a three-second deadline. HTTP 200 confirms availability only. An unhealthy status alone does not restart a running process.

```sh
cat .vm-update/status.json
docker compose logs --tail=100 victoriametrics
docker compose exec -T victoriametrics /vm-healthcheck-r5
docker compose exec -T victoriametrics /victoria-metrics-prod -version
docker inspect --format '{{range .Mounts}}{{println .Source "->" .Destination}}{{end}}' victoria-metrics
```

A failed build or candidate check leaves a running service alone or attempts to restart the stopped service. An activation failure triggers a best-effort restore of the previous image and executable pair. The first transition from the self-contained AdminStalk image copies its server and health probe before replacement. The first installation has no previous pair. The wrapper exits nonzero after a failed deployment even if recovery succeeds. Check `phase`, `failed_stage`, `fallback` and the referenced log. Rolling back executables cannot undo database changes.

## Compare CPU use

```sh
docker top victoria-metrics
docker stats --no-stream victoria-metrics
./cpu.sh 60
```

The [CPU sampler](cpu.sh) requires curl and readable cgroup v2 counters on the local Linux Docker host. It compares process CPU seconds from the HTTP endpoint with container CPU time over the same interval. Set `VM_METRICS_URL` to the full metrics URL if the published port cannot be detected. The script prints both one-core and total-core percentages. Small differences can arise from sampling offsets and the short-lived health probe. Docker statistics may use a much shorter interval than dashboard queries.

For an interactive process view without installing anything inside the server, run the following command and press `q` to exit. The temporary monitor appears in its own output.

```sh
docker run --rm -it --network none --cap-drop ALL --pid=container:victoria-metrics busybox:1.37.0 top -d 2
```

This is an unofficial Community modification. See [source attribution](ATTRIBUTION.txt) and the [Apache 2.0 license](LICENSE).
