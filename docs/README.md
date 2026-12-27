# Project memory

Start here when changing VictoriaMetrics AdminStalk. These notes describe the public R7.1 code at [ab00ee8](https://github.com/chackl1990/victoria-metrics-admin-stalk/commit/ab00ee85fc17219f951bc2dbd963568edb97826d). The [operator guide](../README.md) covers installation and daily use.

| Area | Question |
| --- | --- |
| [Architecture](project-memory/architecture.md) | Which component owns the data and where do the extensions run? |
| [Build and patching](project-memory/build.md) | How does an upstream release become a patched binary? |
| [Deployment and rollback](project-memory/deployment.md) | How do we replace the running binary and recover from failure? |
| [Configuration](project-memory/configuration.md) | Which settings belong in Compose, the environment or YAML? |
| [Monitoring API](project-memory/monitoring.md) | Which rule wins and what happens during an outage? |
| [Downsampling](project-memory/downsampling.md) | How are timestamps, gaps and month boundaries handled? |
| [Retention](project-memory/retention.md) | When can we skip rewriting a disk part? |
| [Maintenance](project-memory/maintenance.md) | How are jobs selected, paced and interrupted? |
| [Range deletion](project-memory/deletion.md) | What happens to concurrent writes and interrupted transactions? |
| [Diagnostics](project-memory/diagnostics.md) | How do we interpret the counters and investigate extra I/O? |
| [Validation](project-memory/validation.md) | What has been exercised and what needs checking before release? |

## Keeping these notes useful

Update the affected topic alongside a behavior change. Record the decision, its reason, the relevant source files and a way to verify it. Identify new baselines when the implementation changes. Keep the [API contract](monitoring-api.md) and [deletion procedure](../DELETE.md) authoritative for callers. Use synthetic examples only. Keep deployment-specific files, internal URLs, logs and data out of this public repository.
