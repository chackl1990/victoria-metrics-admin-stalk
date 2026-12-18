# VictoriaMetrics AdminStalk

AdminStalk builds a single-node VictoriaMetrics Community server from source. It adds age-based downsampling, retention by series, live rules from a monitoring server and deletion within a time range. Docker Compose manages one server and one local data directory.

**Keep a separate, restorable backup.** Aggregation replaces original samples. Retention and deletion remove data permanently. Changing a rule or switching images cannot reconstruct discarded values. Use only one writer per data directory.

## Start the server

Use Docker Engine with BuildKit, Docker Compose v2 with `--wait` support, Git and a POSIX shell. The build downloads a Go image and Community source archives. No host Go installation is required.

```sh
git clone https://github.com/chackl1990/victoria-metrics-admin-stalk.git
cd victoria-metrics-admin-stalk
cp -n .env.example .env
mkdir -p ./victoria-metrics-data
sh config/init.sh
```

Before starting, review [.env.example](.env.example), [compose.yaml](compose.yaml) and the local policy in `config/downsampling.yml`. For an existing installation, set `VM_DATA` to the actual directory containing `data`, `indexdb` and `metadata`. Compose requires the directory to exist. An empty directory starts an empty database.

The supplied Compose file runs as **UID/GID 0:0** and publishes ports on **all IPv4 interfaces**. Set `VM_BIND=127.0.0.1` for host-only access. Restrict ingestion and administrative endpoints to trusted callers. The supplied configuration has no authentication.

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
| `IMAGE_TAG` | `r6-stable` | Local tag under `vm-local` |
| `VM_RULES_URL` | empty | Internal HTTP or HTTPS endpoint. Empty selects local YAML only. |
| `VM_RULES_INTERVAL` | `15m` | Configuration refresh interval from `1m` to `24h` |

Compose sets a 16 GB memory limit, a 12 GB reservation, automatic restart and a five-minute stop grace period. The visibility interval is 500 ms and the query latency offset is zero. The five-minute in-memory flush interval reduces write frequency. Memory pressure and shutdown can trigger earlier writes. A crash can lose buffered samples even on a UPS.

## Downsampling and retention

Both `./update.sh` and `docker compose up` create `config/downsampling.yml` from the example when the file is absent. Run `sh config/init.sh` before first startup to customize it in advance. A regular file is never overwritten, even if it is empty or invalid. Keep an independent backup of your local policy. Git ignores it and the image excludes it.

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

A single background worker processes eligible groups of parts, including existing history. It prioritizes short retention. The default targets are 8 MiB/s read, 2 MiB/s write, 15% active time, 15% free disk reserve and a 30-second pause. A group can span an entire month. Normal merges and ingestion also use disk and CPU. Queries can reflect the policy before physical compaction completes.

## Monitoring rules and reload

The server reads the local YAML first and optionally fetches a complete JSON document by unauthenticated GET at startup and on each refresh. See the [API contract](docs/monitoring-api.md) and [JSON response](docs/rules.example.json).

**The first matching API rule wins over the entire local rule**, including retention. Put seven-day exceptions before broader API selectors. If no API selector matches, local rules apply. An empty JSON rules array deliberately clears remote rules. On download or validation failure the server keeps the last valid document for that URL indefinitely, including across restarts. Without a cached document it uses YAML alone.

```dotenv
VM_RULES_URL=http://monitoring:8080/api/v1/downsampling
VM_RULES_INTERVAL=15m
```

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

Check both pending and active values. The queue refreshes between jobs. An empty queue shows 100% even when zero jobs have run. New work can reduce this percentage. See the [metric reference](docs/monitoring-api.md) for all counters.

## Delete a time range

Use the [preview and deletion procedure](DELETE.md) before calling `POST /api/v1/admin/tsdb/delete_series`. Supply `match[]` and both `start` and `end`. Bounds are inclusive to the millisecond. **Omitting both bounds deletes entire matching series.** A bounded request commits across the affected monthly partitions on this server. Later writes can repopulate the range. After a crash, let the same build complete journal recovery before changing binaries.

## Build, health and recovery

Run `./update.sh` from the project directory. The script builds a candidate locally, verifies its version and waits for Compose health during activation. The [build script](build/compile.sh) checks [known archive digests](build/known-releases.sha256), applies the source changes and compiles the server and probe. Unknown tags without a supplied digest emit a warning. A source change can require manual patch maintenance.

The build starts the server with the example policy in temporary storage. The final image verifies the probe executable. Compose polls `/health` every 30 seconds with a five-second timeout, three retries and a five-minute start period. HTTP 200 confirms availability only. An unhealthy status alone does not restart a running process.

```sh
cat .vm-update/status.json
docker compose logs --tail=100 victoriametrics
docker compose exec -T victoriametrics /vm-healthcheck-r5
```

For a planned shutdown use `docker compose stop` and resume with `docker compose start`. On build or version failure the wrapper leaves a running service alone or tries to restart the previous stopped service. A saved healthy image takes precedence over a different stopped candidate. Activation failure triggers a best-effort restore. The wrapper returns a nonzero exit code on failure even if recovery succeeds. Read `phase`, `failed_stage`, `fallback` and the referenced log in the status file. The first deployment has no previous image to restore.

This is an unofficial Community modification. See [source attribution](ATTRIBUTION.txt) and the [Apache 2.0 license](LICENSE).
