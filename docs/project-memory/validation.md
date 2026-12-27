---
aliases:
- Release validation
- Release-Prüfung
tags:
- adminstalk/release
project: VictoriaMetrics AdminStalk
type: decision-note
---

# Release validation

## Recorded baseline

R7.1 compiled locally against v1.158.0, v1.157.0, v1.156.0, v1.155.0, v1.154.1 and v1.148.7 through v1.148.11. This is a compilation record. Runtime checks of the retention optimization ran on v1.158.0 and v1.148.11. The Docker activation and rollback sequence still needs verification on a Docker host.

One synthetic check used 200,000 retained samples. Original file hashes, inode numbers and modification times stayed unchanged. The worker examined 307 compressed index bytes and wrote a 135-byte hint. These measurements depend on data layout. The invariant is that the original files remain untouched.

## Repeat before releasing related changes

Use an isolated temporary database. Keep private policies and test output outside the public tree.

1. Compile the reference, an adapted release and an LTS release. Verify exported checksums and executable permissions. Check the resolved Compose mounts and confirm that the builder cannot access production storage.
2. Exercise an empty rule set, overlapping selectors, an invalid response, a valid empty response, cache restart and pre-job polling on both sides of 30 seconds.
3. Compare narrow and wide queries at minute, five-minute and month boundaries before and after physical aggregation. Include a signed counter, sparse minutes and an already compacted part.
4. Verify no-op expiry by comparing original files and counters. Restart, corrupt only a disposable hint, change the aggregation method, then shorten a TTL. Confirm that only expired rows disappear and the next deadline survives restart.
5. Exercise concurrent ingestion and bounded deletion across two months. Check adjacent milliseconds, crash recovery and a later backfill.
6. On a disposable Docker host, exercise a failed build and a failed activation. Confirm which image, executable, policy and volume are active after recovery.

## Related notes

- [Build and patching](build.md)
- [Deployment and rollback](deployment.md)
- [Transactional range deletion](deletion.md)
- [Victoria Metrics AdminStalk project memory](../README.md)
