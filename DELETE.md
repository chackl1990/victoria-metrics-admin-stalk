# Delete samples within a time range

**Omitting both time parameters invokes the upstream full-series deletion.** Verify a restorable backup first. Restrict access to the admin endpoint. An HTTP success does not provide an undo operation.

## Preview

The following example targets a single series on the local server. Both bounds are inclusive with millisecond precision. To select the hour starting at 10:00 UTC, end at 10:59:59.999 UTC. Substitute the actual series and dates before running.

```sh
base=http://127.0.0.1:8428
selector='vm_cache_size_bytes{type="promql/rollupResult"}'
start='2026-12-15T10:00:00Z'
end='2026-12-15T10:59:59.999Z'

curl -fsSG "$base/api/v1/export" \
  --data-urlencode "match[]=$selector" \
  --data-urlencode "start=$start" \
  --data-urlencode "end=$end"
```

Check the output and nearby samples. The preview may already reflect downsampling. Once raw readings have been aggregated, only the stored aggregate and its timestamp remain. Removing an individual original reading from that average is impossible without the raw data.

## Submit once

After checking the preview and verifying a backup, run the following command in the same shell.

```sh
curl -fsS -X POST "${base:?}/api/v1/admin/tsdb/delete_series" \
  --data-urlencode "match[]=${selector:?}" \
  --data-urlencode "start=${start:?}" \
  --data-urlencode "end=${end:?}" \
  -w 'HTTP %{http_code}\n'
```

If the server uses `-deleteAuthKey`, include `authKey` in the form. Never commit credentials. HTTP 204 also covers a request with zero matches. Verify the range and the samples on either side afterwards.

- Send a form-encoded POST or a DELETE with URL parameters. Avoid GET for deletion.
- Multiple `match[]` selectors form a union. Each time bound must occur exactly once for a bounded operation. Use RFC 3339 with a time zone, integer Unix seconds up to ten digits or thirteen-digit Unix milliseconds. Equal bounds select a single millisecond.
- Missing one bound, empty or repeated bounds, reversed ranges and unsupported parameters are rejected in bounded mode.
- Index entries can remain after every stored sample for a series has been removed. Retention and background aggregation operate independently.

## Concurrent ingestion and recovery

The transaction covers one bounded request on one local single-node server. It requires exclusive access to the storage directory, reliable fsync and atomic file renames on the same local filesystem. Keep fsync enabled.

1. The server waits for active AddRows batches, publishes pending rows in memory and reserves affected parts. Ingestion can wait during capture, especially while existing merges complete.
2. It builds replacement parts outside the visible manifests. Later batches can proceed, including backfills inside the selected window. A single import request may span several batches. Pause backfills at the source if the window must stay empty. Allow temporary disk space for both originals and replacements.
3. Before switching manifests the server waits for reads and persists a checksummed journal covering all affected months. It installs the manifests under a lock and invalidates query caches. Readers and writers can pause during the switch.
4. Before durable commit the original lists remain authoritative. After commit a restart replays the journal before removing orphaned files. Concurrent deletions and snapshots may wait or return an error. Buffered writes remain subject to normal crash-loss risk.

A client timeout can occur after commit. Inspect the data before retrying because a new request can remove later backfills. Restart with the same build and volume following a crash. Never manually remove `vm-local-range-commit-v1.json` or switch to an older binary during recovery. Stop and investigate any checksum error or missing referenced file. Use a separate verified backup for rollback.
