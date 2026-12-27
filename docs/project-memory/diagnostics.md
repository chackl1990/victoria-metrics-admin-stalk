---
aliases:
- Diagnostics and resource use
- Fehlersuche und Metriken
tags:
- adminstalk/operations
project: VictoriaMetrics AdminStalk
type: decision-note
---

# Diagnostics and resource use

Start with the current server's own metrics. Substitute the configured HTTP address when necessary.

```sh
curl -fsS http://127.0.0.1:8428/metrics | grep '^vm_local_'
```

| Observation | Interpretation |
| --- | --- |
| `maintenance_pending_jobs` and `maintenance_active` both zero | The last scan found no pending work and the worker is idle. |
| `maintenance_skipped_jobs_total` increases | A stage 0 check avoided a rewrite. It also counts toward completed jobs. |
| `maintenance_index_bytes_total` increases with stable `maintenance_output_bytes_total` | Index inspection can run without writing merged samples. The small retention hint is outside the output counter. |
| `maintenance_deleted_rows_total` increases | Successful maintenance removed expired samples or rows of previously deleted series. It excludes downsampling reductions and manual range deletion. |
| `downsampling_api_up` is zero | Check the URL configuration, error count, last success, cache status and active rule count before concluding that polling failed. |

All table names use the `vm_local_` prefix. See the [complete metric reference](../monitoring-api.md). Pending jobs may include the active job until the next scan. Progress is a ratio of job counts since startup. It can decrease when work arrives and cannot predict remaining time.

Compare changes over the same interval. [cpu.sh](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/cpu.sh) compares process and cgroup CPU counters on a Linux Docker host. Check the denominator when comparing a percentage of one core with the share of all cores. A recurring health probe contributes to container CPU. For disk diagnosis compare worker metrics with process and host storage counters. Logical bytes processed are different from physical device writes.

## Related notes

- [Maintenance scheduling](maintenance.md)
- [AdminStalk monitoring API contract](../monitoring-api.md)
- [Deployment and rollback](deployment.md)
- [Victoria Metrics AdminStalk project memory](../README.md)
