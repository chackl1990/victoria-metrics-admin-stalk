---
aliases:
- Configuration ownership
- Konfiguration
tags:
- adminstalk/operations
project: VictoriaMetrics AdminStalk
type: decision-note
---

# Configuration ownership

| Location | Responsibility |
| --- | --- |
| [.env.example](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/.env.example) | Template for host paths, ports, release selection, build CPU limit and the monitoring URL |
| [compose.yaml](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/compose.yaml) | Global five-year retention, listeners, resource limits, query flags, mounts and process lifecycle |
| [settings.example.yml](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/config/settings.example.yml) | Schema 6, age tiers, worker limits, refresh intervals and cache behavior |
| [rules.example.yml](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/config/rules.example.yml) | Inactive template for optional local rules using the version 1 API fields |

[init.sh](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/config/init.sh) creates only `config/settings.yml` when absent. Existing settings remain untouched. The server reads optional `config/rules.yml` beside the settings file. There is no automatic conversion of the former combined policy. Preserve the previous file separately if an older binary needs it during rollback.

## Operational distinctions

- [Policy loading](https://github.com/chackl1990/victoria-metrics-admin-stalk/blob/main/extensions/lib/storage/admin_policy.go) validates settings and rules together. Invalid local configuration prevents startup. A failed live reload leaves the prior published policy in place.
- An empty rule set suspends local downsampling and rule-based expiry. Global retention continues. Disabling maintenance alone stops the worker while query processing and ordinary merges can still apply policy.
- The visibility interval governs early publication of buffered writes. The in-memory flush interval affects writes to disk. The search latency offset affects query behavior. These are independent. Earlier flushes are possible and buffered writes can be lost on a crash.
- Public defaults may differ from a deployed Compose file. Compare the resolved flags before updating. Keep rendered configuration private because it may contain internal addresses.

## Related notes

- [Monitoring API and rule precedence](monitoring.md)
- [Deployment and rollback](deployment.md)
- [Downsampling and query semantics](downsampling.md)
- [Victoria Metrics AdminStalk project memory](../README.md)
