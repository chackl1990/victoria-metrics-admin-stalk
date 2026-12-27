---
aliases:
- Retention and avoiding unnecessary writes
- Aufbewahrung und Schreiblast
tags:
- adminstalk/storage
project: VictoriaMetrics AdminStalk
type: decision-note
---

# Retention and avoiding unnecessary writes

The aim is to avoid rewriting a whole disk part during a retention check when no samples need removal. The original symptom was a sequence of stage 0 merges with identical input and output row counts and sizes. Equal counts alone are insufficient to prove that a file stayed untouched.

## Stage 0 decision

1. [admin_worker.go](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/extensions/lib/storage/admin_worker.go) reserves a part against competing merges. It checks the policy fingerprint and next expiry before scheduling work.
2. [admin_expiry.go](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/extensions/lib/storage/admin_expiry.go) scans compressed block headers and resolves metric names. The minimum timestamp is an actual sample. A value strictly earlier than the cutoff, or a previously deleted series, justifies the normal rewrite. A sample exactly at the cutoff survives.
3. If the complete check finds nothing to remove, the worker leaves the original part files intact. It atomically publishes a small `local-retention.json` beside them. This records the fingerprint, next expiry and a digest tied to the part. A zero next expiry means no shorter local deadline was found.
4. On restart a valid hint can avoid the scan. A missing or corrupt hint can be rebuilt. A failed or interrupted scan must never certify a part as clean.

## Invalidation

[admin_remote.go](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/extensions/lib/storage/admin_remote.go) fingerprints the ordered selectors and durations through the last rule with a retention period. An earlier selector without a duration can mask a later rule. Switching only between `avg` and `last` leaves the fingerprint unchanged. Matching previous R7 fingerprints are accepted.

This optimization covers retention-only checks. Ingestion, ordinary merges, physical downsampling, actual expiry and manual deletion may still write data. Query filtering can hide expired values before physical cleanup.

## Related notes

- [Monitoring API and rule precedence](monitoring.md)
- [Maintenance scheduling](maintenance.md)
- [Diagnostics and resource use](diagnostics.md)
- [Victoria Metrics AdminStalk project memory](../README.md)
