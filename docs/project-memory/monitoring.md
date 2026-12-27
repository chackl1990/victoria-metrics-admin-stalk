---
aliases:
- Monitoring API and rule precedence
- Regelpriorität und API-Cache
tags:
- adminstalk/rules
project: VictoriaMetrics AdminStalk
type: decision-note
---

# Monitoring API and rule precedence

The [wire contract](../monitoring-api.md) and [example response](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/docs/rules.example.json) describe the complete version 1 document. [admin_remote.go](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/extensions/lib/storage/admin_remote.go) owns validation, publication, persistence and polling.

## Rule selection

The first matching API rule owns the entire decision, including retention. Otherwise the first matching local rule wins. A broad API selector can override a narrow local expiry. Put raw seven-day exceptions for conntrack and Ruby GC before broad matches in the authoritative source when required. An unmatched series uses `last` only if a rule set is active.

The bounded [selector index](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/extensions/lib/storage/admin_selectors.go) narrows candidates by metric name. It must still check labels and original ordering. Never cache a final decision solely by metric name.

## Freshness and failure

By default, the server fetches at startup, every 900 seconds and before a maintenance job. A successful poll less than 30 seconds old avoids a redundant pre-job request. Local settings and rules are checked on refresh. Published policies are immutable for running jobs.

An empty valid API array clears prior API rules. A failed request or invalid response falls back to the last accepted document by default, then to local rules alone if unavailable. The persistent cache at `/data/adminstalk/downsampling-cache.json` is tied to the URL and checksummed. With unlimited cache age, unchanged polls avoid rewriting an intact cache. After an offline restart the restored timestamp can therefore predate the last successful poll.

Treat the rules endpoint as privileged. It can change retention. Restrict network access and keep the live URL outside Git.

## Related notes

- [AdminStalk monitoring API contract](../monitoring-api.md)
- [Configuration ownership](configuration.md)
- [Retention and avoiding unnecessary writes](retention.md)
- [Victoria Metrics AdminStalk project memory](../README.md)
