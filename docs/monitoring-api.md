---
aliases:
- AdminStalk monitoring API contract
- API-Vertrag
tags:
- adminstalk/rules
project: VictoriaMetrics AdminStalk
type: reference
---

# AdminStalk monitoring API contract

Implement one read-only route on the monitoring server. VictoriaMetrics calls it on startup and every 15 minutes by default. This is a pull interface. The monitoring service does not need write access to VictoriaMetrics, its data directory or the Docker socket.

## Response

Accept an unauthenticated HTTP GET on a stable internal URL, for example `/api/v1/downsampling`. Return HTTP 200, Content-Type application/json, and a complete UTF-8 JSON document like [rules.example.json](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/docs/rules.example.json). Preserve array order. The endpoint must be reachable from the VM container. Inside that container, localhost refers to VictoriaMetrics itself.

```json
{
  "version": 1,
  "rules": [
    {"name":"connection-tracking","match":"{__name__=~\"conntrack.*|device_nf_conntrack(_.*)?|monitor_ruby_gc_.*\"}","enabled":false,"retention":"7d"},
    {"name":"office-cpu","match":"device_cpu_usage{job=\"office\"}","primary":"avg"},
    {"name":"signed-energy","match":"power_total_kwh","primary":"last"}
  ]
}
```

| Field | Contract |
| --- | --- |
| version | Required integer 1. This is independent of the YAML schema version. |
| rules | Required array of 0–4096 rules. Return the entire set on every request. |
| name | Unique, nonempty string. |
| match | One Prometheus metric or label selector, up to 8192 bytes. Regexes match full label values. |
| enabled | Optional boolean, defaults to true. False preserves original samples while retention still applies. |
| primary | Required for enabled rules. Use avg for an arithmetic mean or last for the final signed value. |
| retention | Optional positive duration such as 7d, 90d or 2y. Supported units are ms, s, m, h, d, w and y. Cannot extend the local global retention limit. |

Use lowercase keys and omit unused optional fields. Do not send nulls, additional fields, duplicate keys, comments or trailing JSON. The HTTP client accepts at most 4 MiB, defaults to a 10-second timeout, and does not follow redirects. Return a non-200 status such as 503 on internal errors. **An empty rules array is an intentional reset** to YAML and replaces the last good API document. Do not return an empty array to signal a failed database lookup.

## Precedence and retention

1. The first matching API rule wins, including over a local YAML match. Put specific rules first. A second API match increments the conflict counter and does not change the result.
2. An API match covers the entire rule. With no retention field, only global retention applies. An API wildcard can therefore override seven-day YAML expiry. Put the explicit raw seven-day rule from the example first if that exception must always hold.
3. For series without an API match, use the first match in optional `config/rules.yml` with the same version 1 document structure. Unmatched series use last only when at least one rule exists. Without rules, local downsampling and expiry stop. Keep the two age thresholds, worker limits and global retention in local configuration.

Retention changes can permanently delete history. Use HTTP only on a trusted isolated network. Anyone able to change the response could set destructive retention rules. Use HTTPS if the network is not trusted. Do not include credentials in the URL or commit the actual endpoint to Git.

## VictoriaMetrics side

Set these values in the local, ignored `.env` file. Leave VM_RULES_URL empty for YAML-only operation.

```dotenv
VM_RULES_URL=http://monitoring:8080/api/v1/downsampling
```

Configure `api.refresh_interval_seconds` in `config/settings.yml` from 60 to 86400 seconds. Before every maintenance job the service also checks the local files and requests the API unless the last successful refresh was less than 30 seconds ago. Recreate the service to pick up environment changes. Editing the mounted YAML or changing the API response needs no rebuild. Wait for the next poll or request a reload.

```sh
curl -fsS -X POST http://127.0.0.1:8428/api/v1/admin/downsampling/reload
curl -fsS http://127.0.0.1:8428/metrics | grep '^vm_local_'
```

The reload endpoint reuses the rollup cache reset authorization and CSRF checks. Restrict its network access. The response includes source (api, cache or yaml), changed, api_rules and degraded. A successful response with degraded=true means fallback is in use. Invalid local YAML keeps the active policy on reload and prevents startup when no valid local base exists. A changed policy is published atomically under the query gate with a rollup cache reset. An active maintenance job keeps its original policy. Reload cannot restore discarded samples or guarantee recomputation of completed groups.

A changed, valid response is stored in `/data/adminstalk/downsampling-cache.json` using an atomic file replacement and checksum. By default the last accepted document has no time limit. After a network or validation failure the service uses its previous document, or YAML alone if none is available. The file is associated with a hash of the URL. Changing or clearing the URL prevents reuse of an unrelated cache. Protect this directory and its backups.

## Metrics

| Name | Interpretation |
| --- | --- |
| vm_local_downsampling_api_up | 1 after the last successful API fetch and validation, 0 when offline or disabled |
| vm_local_downsampling_api_last_success_timestamp | Unix seconds of the latest successful poll. An offline restart restores the timestamp of the last cache write, which may be older |
| vm_local_downsampling_cache_active | 1 when serving cached remote rules during an outage |
| vm_local_downsampling_api_errors_total | Failed downloads or API validation attempts |
| vm_local_downsampling_rules_active | Loaded API and local selectors including raw exceptions, not distinct series |
| vm_local_downsampling_rules_conflicts_total | Evaluations with multiple API matches, not a count of distinct conflicts |
| vm_local_downsampling_config_reload_total | Accepted refreshes including unchanged and fallback refreshes |
| vm_local_downsampling_config_errors_total | Failed configuration reloads |
| vm_local_maintenance_active | 1 during a background job, otherwise 0 |
| vm_local_maintenance_jobs_total | Completed jobs since process start, including successful checks that avoided a rewrite |
| vm_local_maintenance_skipped_jobs_total | Stage 0 checks that found nothing to remove and left the part files unchanged |
| vm_local_maintenance_deleted_rows_total | Samples physically removed by successful maintenance merges for expiry or previously deleted series. Excludes downsampling reductions and manual range deletion |
| vm_local_maintenance_index_bytes_total | Compressed block index bytes examined by retention prechecks, included in maintenance input bytes |
| vm_local_maintenance_errors_total | Background failures since process start |
| vm_local_maintenance_input_bytes_total | Input bytes processed by maintenance |
| vm_local_maintenance_output_bytes_total | Compressed output from maintenance merges. Excludes check metadata, filesystem overhead and ordinary VM writes |
| vm_local_maintenance_pending_jobs | Eligible disk jobs at the last worker scan |
| vm_local_maintenance_pending_bytes | Estimated compressed input bytes for those jobs |
| vm_local_maintenance_pending_partitions | Months with eligible work |
| vm_local_maintenance_progress_percent | Integer 100 × completed jobs since startup / (completed + pending). Empty queue shows 100. |

The worker refreshes estimates between jobs. Active jobs count until the next scan. Progress can decrease with new work and is neither a byte percentage nor an ETA. Application metrics are separate from the host-side update report in `.vm-update/status.json`.

## Retention and disk writes

Stage 0 reserves one immutable disk part and checks its compressed block index and metric names first. The first expired sample or deleted series triggers the normal merge. Otherwise the worker leaves the data, timestamps, index and original metadata files in place. It saves the policy fingerprint and earliest next expiry in a small `local-retention.json` file beside them. A zero next expiry means the part contains no samples with a shorter local retention deadline. An invalid hint is ignored. The next eligible check can rebuild it.

The fingerprint includes selectors and retention durations up to the final retention rule, in API-first order. Earlier selectors can prevent a later expiry rule from matching. Changing only aggregation methods does not invalidate the check. Existing R7 metadata also remains valid when its original rule fingerprint matches.

A skipped job counts as completed. After restart the counters start at zero and the worker uses the persisted results. To observe avoided rewrites, compare changes in `vm_local_maintenance_skipped_jobs_total`, `vm_local_maintenance_deleted_rows_total` and `vm_local_maintenance_output_bytes_total`. Metadata persistence, normal VictoriaMetrics merges, ingestion and stages 1 and 2 can still write to disk. Stage 1 and stage 2 perform downsampling independently of expiry.

## Related notes

- [Monitoring API and rule precedence](project-memory/monitoring.md)
- [Diagnostics and resource use](project-memory/diagnostics.md)
- [Victoria Metrics AdminStalk project memory](README.md)
