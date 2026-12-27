---
aliases:
- Maintenance scheduling
- Wartungsjobs
tags:
- adminstalk/operations
project: VictoriaMetrics AdminStalk
type: decision-note
---

# Maintenance scheduling

[admin_worker.go](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/extensions/lib/storage/admin_worker.go) runs one cooperative worker. The goal is to preserve query and ingestion capacity while clearing a historical backlog in small steps.

| Stage | Work |
| --- | --- |
| 0 | Check one disk part for expiry while preserving its prior resolution |
| 1 | Advance an eligible group to the first tier |
| 2 | Advance an eligible group to the second tier |

## Scheduling decisions

The worker estimates backlog at startup and after each job. With no pending work it waits 3,600 seconds by default. Pending work uses a 30-second pause before the first startup job, between jobs and before retrying deferred work. Work found after an idle wait can start immediately. A timing reload accounts for elapsed waiting time.

Before a job, refresh policy outside part reservations. Give short retention a first pass. Avoid parts undergoing a merge. Group overlapping target windows for downsampling so one bucket is not split across separate jobs. Range deletion can make the worker yield.

## Resource limits

The public defaults target 8 MiB/s input, 2 MiB/s output and 15 percent active elapsed time. The worker checks free space for the replacement and a 15 percent reserve. These are cooperative limits. Other processes and normal VM operations can use additional CPU and I/O.

For troubleshooting, inspect [queue and I/O counters](diagnostics.md) together. The scan interval governs idle maintenance only. It does not control API polling, explicit deletes or disk flushes.

## Related notes

- [Retention and avoiding unnecessary writes](retention.md)
- [Monitoring API and rule precedence](monitoring.md)
- [Diagnostics and resource use](diagnostics.md)
- [Victoria Metrics AdminStalk project memory](../README.md)
