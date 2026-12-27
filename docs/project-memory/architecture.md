# Architecture

The goal is responsive single-node ingestion and querying while keeping background CPU, memory and disk writes low. The server is a patched VictoriaMetrics Community executable. The [source attribution](../../ATTRIBUTION.txt) records the origins of the adaptations. No Enterprise binary or license key is distributed.

## Ownership

One server owns the storage directory. A second process rewriting live parts would bypass merge reservations, active readers and transaction recovery. Maintenance therefore runs inside the storage engine. The disposable compiler has no access to the production database. The monitoring service supplies rules over HTTP and has no filesystem role.

## Where to change behavior

- [Integration patch](../../extensions/integration.patch) connects startup flags, ingestion visibility, query processing, merges, deletion and recovery to upstream code. The [LTS patch](../../extensions/compat/lts.patch) supplies corresponding hooks for the supported LTS line.
- [Storage extensions](../../extensions/lib/storage) implement the policy, rule loading, background work and range transactions. The [HTTP parser](../../extensions/app/vmselect/prometheus/delete_window.go) handles deletion bounds.
- [Compose](../../compose.yaml) describes the runtime. The host [update wrapper](../../update.sh) controls activation. Neither container needs a Docker socket.

Raw samples can be visible in memory before durable storage. Query-time aggregation can be visible before a physical merge. Neither observation proves that a disk job completed.

[Project memory](../README.md)
