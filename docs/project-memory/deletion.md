# Transactional range deletion

Follow the [preview and execution procedure](../../DELETE.md) before sending a request. **Omitting both bounds selects upstream full-series deletion.** A bounded request needs exactly one start and one end. Both are inclusive to the millisecond. Equal bounds select one millisecond.

## Transaction boundary

The [HTTP parser](../../extensions/app/vmselect/prometheus/delete_window.go) validates the window. The [storage transaction](../../extensions/lib/storage/delete_window.go) covers the affected monthly manifests on one server with exclusive storage ownership.

- Capture waits for active ingestion batches, publishes buffered data and reserves source parts. The worker yields to this operation.
- Replacement parts are staged outside the visible manifests. Unaffected parts are skipped. Later writes can proceed and can repopulate the selected interval. Pause backfills at the source if the interval must stay empty.
- Publication waits for readers, durably records a checksummed journal and installs the manifests under a lock. Query caches are invalidated. Reliable fsync and atomic renames on the same filesystem are essential.

## Recovery

Before durable commit the original manifests remain authoritative. After commit the same build must finish recovery on the same volume. Never delete `vm-local-range-commit-v1.json` by hand. Investigate checksum errors or missing parts before changing binaries. A timeout can occur after commit, so verify before retrying. An aggregate cannot be decomposed to undo an individual original reading.

[Project memory](../README.md)
