---
aliases:
- Build and patching
- Build und Patches
tags:
- adminstalk/release
project: VictoriaMetrics AdminStalk
type: decision-note
---

# Build and patching

Builds run on demand through the host wrapper and a disposable Compose builder. The source archive is unpacked in temporary storage. The local extensions stay alongside the build definition so an upstream upgrade can be reviewed and reproduced.

## Release selection

[compile.sh](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/build/compile.sh) resolves `VM_VERSION=latest` or accepts a pinned tag. An explicit `VM_SHA256` takes precedence over [known digests](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/build/known-releases.sha256). A mismatch stops the build. An unknown digest currently produces a warning and allows compilation. Pin both values when exact reproducibility matters.

## Integration paths

- [integrate.sh](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/build/integrate.sh) checks and applies the reference patch directly for v1.158.0. Versions v1.148.7 through v1.148.11 use the separate LTS patch.
- Other tags use [adapt.go](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/build/adapt.go) with a verified reference archive. Review changed upstream functions when adaptation reports a conflict. Avoid forcing an unchecked patch.
- The compiler copies extension sources, rejects filename collisions and applies the release-specific adapters. Changes to metric-name lookup must also account for the older signature without a date argument.

[export.sh](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/build/export.sh) exports the server, health probe, licenses and SHA256SUMS into an empty candidate directory. The old multi-stage image workflow is retired. Keep Dockerfile, compiler, exporter and wrapper from a consistent checkout. Read the failed stage in the build log before changing the pinned release.

## Related notes

- [Architecture](architecture.md)
- [Deployment and rollback](deployment.md)
- [Release validation](validation.md)
- [Victoria Metrics AdminStalk project memory](../README.md)
