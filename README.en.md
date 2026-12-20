# reliable-trade

[简体中文](README.md) | **English**

An experimental Go + Kubernetes project for practicing cloud-native trading reliability across V0.x milestones. It models a simulated e-commerce trade lifecycle—order creation, inventory reservation, payment, cancellation, timeout closing, and full refunds—backed by reconciliation across orders, payments, inventory, and status logs. Operational drills cover zero-downtime rolling upgrades, canary rollouts with automatic metric-driven abort, Redis circuit-breaking degradation, Outbox + RabbitMQ reliable messaging with DLQ replay, MySQL Binlog point-in-time recovery (PITR), load/capacity benchmarking, and compound fault injection.

Designed for backend engineers and platform engineers exploring transaction boundaries, idempotency, multi-tenant isolation, progressive delivery, and disaster recovery locally. All trades use synthetic data and a simulated payment channel. See [Known Limitations](#known-limitations) for scope and verification boundaries.

## Architecture

`server` and `worker` run from the same container image, serving HTTP APIs and background jobs respectively. Business logic is structured as a modular monolith (`user`, `order`, `payment`, `inventory`) with MySQL local transactions as the single source of truth for core writes. Tenant identity is extracted strictly from verified JWTs and enforced via shared tables with `tenant_id` isolation.

- **MySQL 8.4**: Transactional source of truth with Expand-only migrations, `ROW` binary logging, and Binlog PITR support.
- **Redis 7.4**: Non-transactional read cache (`GET /api/v1/inventories/:sku`) and distributed auth rate limiting; automatically circuit-breaks and degrades to MySQL / local rate limiting on outage without failing `/readyz` (`200 degraded`) or dropping traffic.
- **RabbitMQ 4.1**: Transactional Outbox relay with Publisher Confirm, versioned JSON envelopes, per-consumer `(consumer, event_id)` transactional deduplication, exponential backoff retry queues, and dead-letter queue (DLQ) inspection/replay (`devtool mq-replay`).

```mermaid
flowchart LR
    client["Client / Mock Payment Callback"] --> gateway
    subgraph lab["Single-Node K3s / Local Lab"]
        gateway["Traefik · Gateway API"] --> stable["stable server · HTTP API"]
        gateway --> canary["canary server · HTTP API"]
        stable --> mysql[("MySQL 8.4 · Source of Truth + Outbox")]
        canary --> mysql
        worker["worker · Expiry / Refund / Outbox Relay / MQ Consumers"] --> mysql
        stable --> redis["Redis 7.4 · Degradable Cache & Rate Limit"]
        canary --> redis
        worker --> mq["RabbitMQ 4.1 · Confirm / Retry / DLQ"]
        prometheus["Prometheus"] -. scrape .-> stable
        prometheus -.-> canary
        prometheus -.-> worker
        argo["Argo Rollouts · Optional"] -. query .-> prometheus
        argo -. weights .-> gateway
        migrate["migrate · Expand-only DDL"] --> mysql
        reconcile["reconcile · Invariant Audit"] --> mysql
    end
```

### Delivery & Recovery Pipeline

```mermaid
flowchart LR
    src["main commit / SemVer tag"] --> ci["GitHub Actions · Test, Build, Scan"]
    ci --> registry["GHCR · SHA or SemVer Image"]
    registry --> migrate["K3s · Expand Migration Job"]
    migrate --> rollout["server Rolling Update or Canary"]
    rollout --> worker["Promote worker After server"]
    worker --> audit["Post-Release Reconcile Job"]
    rollout -->|Canary Analysis Failed| stable["Auto-Abort Back to stable"]
    rollout --> rollback["Manual Image + Config Rollback"]
    rollback --> audit
```

PRs changing code or manifests run full unit/integration/chaos tests, `promtool` rule tests, reproducible image builds, and Trivy + Gitleaks scans. Merges to `main` publish images tagged with the full Git SHA; `v0.2.x`–`v0.9.x` tags publish SemVer images to GHCR. See [CI workflow](.github/workflows/ci.yml) and [v0.5.0 Release Notes](docs/releases/v0.5.0.md).

## Quick Start

### 1. One-Command Demo

Run two-tenant end-to-end simulated trades and reconciliation right away:

```bash
bash scripts/demo.sh compose
# Or against an already-deployed K3s cluster:
bash scripts/demo.sh k8s
```

See [Demo Runbook](docs/runbooks/demo.md) for configuration and expected fields.

### 2. Local Docker Compose Stack

Requires Docker with Compose v2:

```bash
docker compose -f deploy/compose/docker-compose.yml up -d --build
docker compose -f deploy/compose/docker-compose.yml ps -a
curl -fsS http://127.0.0.1:8080/healthz
curl -fsS http://127.0.0.1:8080/readyz
```

Expected: `migrate` exits `0`, `server` and `worker` stay running, `/healthz` reports status & version, and `/readyz` reports `mysql`, `redis`, and `rabbitmq` all `ok`. If default host ports conflict, see [deploy/compose/.env.example](deploy/compose/.env.example).

### 3. Deploy to Single-Node K3s

Requires a Linux amd64 node, Kubernetes 1.35+, default StorageClass, and cluster DNS. See [deploy/k8s/README.md](deploy/k8s/README.md) for GHCR pull secrets and full instructions:

```bash
kubectl apply -f deploy/k8s/gateway/k3s-traefik-gateway-api.yaml
kubectl wait --for=create gatewayclass/traefik --timeout=180s
kubectl wait --for=condition=Accepted gatewayclass/traefik --timeout=180s
IMAGE=ghcr.io/ethanchenlabs/reliable-trade:v0.5.0 bash deploy/k8s/deploy.sh
kubectl -n reliable-trade get deploy,sts,pod,job,pvc
kubectl -n kube-system port-forward service/traefik 18080:80
```

Enable observability with `kubectl apply -k deploy/k8s/observability`, manual canary routing via `scripts/canary.sh`, or automated progressive delivery with [Argo Rollouts Runbook](docs/runbooks/argo-rollouts.md).

## Verified Reliability Drills & Benchmarks

| Area | Highlight | Report / Runbook |
| --- | --- | --- |
| Automated Canary Abort | 5xx fault auto-aborted in ~110s at 5% traffic; 18,150 trades matched, `ERROR 0` | [Report](docs/reports/2026-12-13-argo-canary-abort.md) · [Runbook](docs/runbooks/argo-rollouts.md) |
| Expand/Contract Migrations | Old & new app versions verified concurrently during Expand DDL + backfill | [Report](docs/reports/2026-12-14-expand-contract.md) · [Rollback Runbook](docs/runbooks/rollback.md) |
| Redis Circuit-Breaking Degradation | `/readyz` stays `200 degraded`, cold-start works without Redis, 10 fast-fail reads in `19.44ms`, auto-recovers without restart | [Report](docs/reports/2026-12-20-redis-degradation.md) · [Runbook](docs/runbooks/redis-recovery.md) |
| Outbox & RabbitMQ Idempotency | Publisher Confirm, commit-before-ACK crash dedup, dual-version compatibility, retry/DLQ + `devtool mq-replay` | [Report](docs/reports/2026-12-20-outbox-mq.md) · [Runbook](docs/runbooks/outbox-mq.md) |
| MySQL Backup & Binlog PITR | Isolated `mysql:8.4` full + Binlog restore by datetime (`3s` RTO) and position (`2s` RTO), `RPO = 0`, `ERROR 0` | [Report](docs/reports/2026-12-20-mysql-backup-pitr.md) · [Runbook](docs/runbooks/mysql-backup-pitr.md) |
| Load & Capacity Benchmark | 10-SKU burst `119.3 TPS` (100% success, HTTP P99 `122.6ms`); single hot-SKU InnoDB lock ceiling `~30.4 TPS`; 5,980 orders reconciled `ERROR 0` | [Report](docs/reports/2026-12-20-load-capacity-report.md) · [Load Client](tests/load/README.md) |
| Compound Chaos & Failover | Simultaneous Redis blackhole + RabbitMQ cut + MySQL transient outage under load + 2-replica failover; `ERROR 0` | [Report](docs/reports/2026-12-20-chaos-fault-injection.md) · [Incident Triage](docs/runbooks/incident-recovery.md) |

## Known Limitations

- Single-node K3s and single-instance MySQL, Redis, and RabbitMQ are single points of failure. Drill reports cover single-node experimental failure and delivery scenarios rather than multi-AZ production HA.
- Payments and refunds use a simulated HMAC-signed channel; refunds are full-amount only. Default configs and secrets are for local lab use only (`prod` refuses default secrets).
- Multi-tenancy uses shared database/tables guarded by JWT extraction, repository tenant scopes, and cross-tenant integration tests.
- Automated canary promotion requires Traefik Gateway API, Argo Rollouts (+ Gateway API plugin), Prometheus, and sufficient request/order samples.

## Documentation & Contributing

- **Architecture & Decisions**: [State Machines](docs/architecture/state-machines.md), [Data Model](docs/architecture/data-model.md), [Reconciliation](docs/architecture/reconciliation.md), [Metrics](docs/architecture/metrics.md), [ADRs](docs/adr/README.md)
- **Operations & Recovery**: [Incident Recovery Triage](docs/runbooks/incident-recovery.md), [Local Development](docs/runbooks/local-development.md), [K3s Deployment](deploy/k8s/README.md), [MySQL PITR](docs/runbooks/mysql-backup-pitr.md), [Redis Recovery](docs/runbooks/redis-recovery.md), [Outbox & MQ](docs/runbooks/outbox-mq.md)
- **Releases & Roadmap**: [V1.0 Development Plan](docs/development-plan.md), [v0.5.0 Release Notes](docs/releases/v0.5.0.md), [Roadmap](docs/reliable-trade-plan.md), [Changelog](CHANGELOG.md)
- **Contributing**: See [CONTRIBUTING.md](CONTRIBUTING.md) and [SECURITY.md](SECURITY.md).

Licensed under the [MIT License](LICENSE).
