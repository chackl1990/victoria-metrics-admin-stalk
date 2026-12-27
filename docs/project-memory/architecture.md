---
aliases:
- Architecture
- Architektur
tags:
- adminstalk/design
project: VictoriaMetrics AdminStalk
type: decision-note
---

# Architecture

The goal is responsive single-node ingestion and querying while keeping background CPU, memory and disk writes low. The server is a patched VictoriaMetrics Community executable. The [source attribution](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/ATTRIBUTION.txt) records the origins of the adaptations. No Enterprise binary or license key is distributed.

## Ownership

One server owns the storage directory. A second process rewriting live parts would bypass merge reservations, active readers and transaction recovery. Maintenance therefore runs inside the storage engine. The disposable compiler has no access to the production database. The monitoring service supplies rules over HTTP and has no filesystem role.

## Where to change behavior

- [Integration patch](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/extensions/integration.patch) connects startup flags, ingestion visibility, query processing, merges, deletion and recovery to upstream code. The [LTS patch](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/extensions/compat/lts.patch) supplies corresponding hooks for the supported LTS line.
- [Storage extensions](https://github.com/chackl1990/victoria-metrics-admin-stalk/tree/main/extensions/lib/storage) implement the policy, rule loading, background work and range transactions. The [HTTP parser](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/extensions/app/vmselect/prometheus/delete_window.go) handles deletion bounds.
- [Compose](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/compose.yaml) describes the runtime. The host [update wrapper](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/update.sh) controls activation. Neither container needs a Docker socket.

Raw samples can be visible in memory before durable storage. Query-time aggregation can be visible before a physical merge. Neither observation proves that a disk job completed.

## Related notes

- [Build and patching](build.md)
- [Configuration ownership](configuration.md)
- [Maintenance scheduling](maintenance.md)
- [Victoria Metrics AdminStalk project memory](../README.md)
