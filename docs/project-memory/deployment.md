---
aliases:
- Deployment and rollback
- Bereitstellung und Rollback
tags:
- adminstalk/release
project: VictoriaMetrics AdminStalk
type: decision-note
---

# Deployment and rollback

The public [Compose file](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/compose.yaml) runs the official image with the locally built server and probe mounted read-only. The [wrapper](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/update.sh) selects the runtime tag from the compiled release. The image tag alone cannot identify the executable running inside it.

## Update sequence

1. Verify a restorable backup, the existing Compose project name and the resolved `VM_DATA` mount. Preserve local environment and configuration files. An empty directory can appear to be a new database.
2. Run `./update.sh` from the existing project. Keep the current server running during compilation. The wrapper serializes updates with `.vm-update/lock`.
3. Verify checksums and executable permissions. The isolated candidate check uses temporary storage and no network. It cannot verify the production API or the production data mount.
4. Compose recreates the service with the candidate. A short interruption is possible. Keep the release directories targeted by `bin/current`, `bin/previous` and live bind mounts.

## Failure boundaries

Inspect `.vm-update/status.json` and the referenced log for the failed phase and fallback result. A build failure leaves a running server in place. A stopped service may be restarted. Activation failure invokes best-effort recovery using the matching image and executable pair. The first deployment may have no previous pair.

The public deployment uses a periodic health check. If a local deployment disables it, verify HTTP readiness explicitly before recording success. Keep local Compose and wrapper changes together. A binary rollback cannot restore removed samples. Complete [transaction recovery](deletion.md) before switching builds after a crash.

## Related notes

- [Build and patching](build.md)
- [Configuration ownership](configuration.md)
- [Diagnostics and resource use](diagnostics.md)
- [Victoria Metrics AdminStalk project memory](../README.md)
