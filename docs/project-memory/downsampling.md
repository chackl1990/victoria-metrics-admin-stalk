---
aliases:
- Downsampling and query semantics
- Verdichtung und Mittelwerte
tags:
- adminstalk/storage
project: VictoriaMetrics AdminStalk
type: decision-note
---

# Downsampling and query semantics

The default policy keeps 30 days of raw data, then one-minute values until day 400, then five-minute values. Global retention applies separately. Only complete windows that have aged past the threshold qualify. A disk group containing multiple methods waits for both window types to finish.

## Method decisions

- Use `avg` for explicitly selected gauges. Equal weight goes to each observed sample within a minute, then to each observed minute mean within five minutes. Direct ingestion of old raw data follows the same two steps. Missing minutes contribute no weight. Empty windows produce no sample.
- Center averages on UTC boundaries to avoid shifting the series. A value at 12:05 covers [12:02:30, 12:07:30) at five-minute resolution. At one-minute resolution it covers [12:04:30, 12:05:30). The upper endpoint belongs to the next window.
- Use `last` for counters, signed totals, ambiguous sensors and unmatched metrics under an active policy. Keep the final actual timestamp and signed value in the left-aligned window. No reset inference or time weighting is applied.

## Month boundaries and existing data

[admin_policy.go](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/extensions/lib/storage/admin_policy.go) expands historical reads to include neighboring samples and clips the merged result to the requested range. [admin_worker.go](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/extensions/lib/storage/admin_worker.go) retains inputs around month boundaries in their own parts. Normal merged queries combine both halves. Physical block exports can therefore differ from a merged query.

Existing parts carrying earlier aggregation markers keep their timestamps at the same tier. No historical conversion is scheduled. A later tier can only use the retained values. If an ordinary merge lost the older markers, the earlier alignment cannot reliably be reconstructed.

## Related notes

- [Configuration ownership](configuration.md)
- [Retention and avoiding unnecessary writes](retention.md)
- [Release validation](validation.md)
- [Victoria Metrics AdminStalk project memory](../README.md)
