---
aliases:
- Victoria Metrics AdminStalk project memory
- AdminStalk project memory
- Projektgedächtnis
tags:
- adminstalk/index
project: VictoriaMetrics AdminStalk
type: index
---

# Victoria Metrics AdminStalk project memory

Start here when changing VictoriaMetrics AdminStalk. These notes describe the public R7.1 code at [ab00ee8](https://github.com/chackl1990/victoria-metrics-admin-stalk/commit/ab00ee85fc17219f951bc2dbd963568edb97826d). The [operator guide](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/README.md) covers installation and daily use.

## Start with a task

- **Investigate disk writes** — [Read the counters](project-memory/diagnostics.md), [identify the job stage](project-memory/maintenance.md) and [check when a rewrite is necessary](project-memory/retention.md).
- **Change sampling rules** — [Check precedence](project-memory/monitoring.md), [review the API fields](monitoring-api.md) and [verify window boundaries](project-memory/downsampling.md).
- **Deploy a release** — [Build the binary](project-memory/build.md), [validate the candidate](project-memory/validation.md) and [review rollback](project-memory/deployment.md).
- **Remove samples** — [Review range boundaries and recovery](project-memory/deletion.md) before submitting a request.

## Topics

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

## Using Obsidian

Open the repository’s `docs` folder as a vault and start with `README.md`. The notes use relative Markdown links. Open the local graph of a topic to see related decisions, or search for `tag:#adminstalk/storage` to find the storage notes. English titles and German aliases work in the quick switcher. Source files outside the vault open on GitHub.

For new notes, use Markdown links with relative paths. Keep personal workspace settings local. No community plugins are required.

## Keeping these notes useful

Update the affected topic alongside a behavior change. Record the decision, its reason, the relevant source files and a way to verify it. Identify new baselines when the implementation changes. Keep the [API contract](monitoring-api.md) and [deletion procedure](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/DELETE.md) authoritative for callers. Use synthetic examples only. Keep deployment-specific files, internal URLs, logs and data out of this public repository.
