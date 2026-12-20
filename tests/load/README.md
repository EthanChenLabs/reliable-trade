# 滚动升级与回滚负载客户端

在独立的 Kubernetes 实验命名空间运行本工具。客户端按固定速率尝试启动交易。每笔先下单，随后发起支付并发送签名的模拟渠道回调，或在支付前取消订单。客户端记录每笔交易的终态和每次 HTTP 尝试。

## 准备

- 准备专用实验租户、可售商品和库存，再通过注册 API 创建实验账号。可售库存建议大于 `rate × duration`，避免售罄干扰验收。测试用 SKU、租户和账号每次独立创建。`-sku` 支持逗号分隔多个 SKU（如 `CAP-01,CAP-02,...`），按轮询分发以区分多商品均衡负载与单热点 SKU 行锁竞争。
- 使用集群内可访问的 server Service 地址，例如 `http://server.reliable-trade-load.svc.cluster.local:8080`。可将 Linux 二进制放到实验集群内运行。普通 `kubectl port-forward service/server` 会绑定单个 Pod，滚动时该连接可能退出，不能用来衡量 Service 的实际副本切换。
- 在客户端进程环境中设置 `LOAD_PASSWORD` 和实验环境中的 `RT_PAYMENT_MOCK_SECRET`。核对数据库时另设 `RT_MYSQL_DSN`，使用有查询权限的账户。日志和命令参数无需包含这些凭据。

可用以下 SQL 创建一组全新的测试租户和商品。把 `rt-load-demo` 改为本次测试的唯一租户编码，只在实验库执行。

```sql
START TRANSACTION;
INSERT INTO tenants (code, name) VALUES ('rt-load-demo', 'Load drill');
SET @tenant = LAST_INSERT_ID();
INSERT INTO products (tenant_id, sku, name, price_amount)
VALUES (@tenant, 'LOAD-001', 'Simulated item', 1990);
INSERT INTO inventories (tenant_id, product_id, available)
VALUES (@tenant, LAST_INSERT_ID(), 2000);
SELECT @tenant AS tenant_id;
COMMIT;
```

用 `POST /v1/auth/register` 在该租户下注册 `load@example.test`。客户端运行时会经 `/v1/auth/login` 获取 JWT。

## 持续负载

以下命令从仓库根目录启动。阶段文件由操作者更新，负载客户端读取每笔交易发起时的阶段。每次运行使用新的 `-run-id` 和日志路径。

```bash
mkdir -p tmp
printf '%s\n' baseline > tmp/load-phase
go run ./tests/load run \
  -url "$LAB_API" -tenant rt-load-demo -sku LOAD-001 \
  -run-id rt-load-demo -rate 3 -duration 190s -inflight 8 -cancel-every 5 \
  -phase-file tmp/load-phase -journal tmp/load.jsonl
```

负载运行期间，在另一终端按下列顺序执行。若客户端运行在集群内，将阶段文件放在客户端和操作者都能修改的位置。

```bash
mark_phase() { printf '%s\n' "$1" > tmp/load-phase.new && mv tmp/load-phase.new tmp/load-phase; }

mark_phase upgrade
scripts/upgrade.sh "$TARGET_IMAGE"
mark_phase upgraded
# 留出一段时间，采样新版本上的交易。
mark_phase rollback
scripts/rollback.sh --yes
mark_phase recovered
```

用 `KUBE_CONTEXT` 和 `NAMESPACE` 指定实验环境。发布前确认基线和目标镜像均就绪，并预留足够的负载时长覆盖两次变更。完整命令和回滚条件见 [升级与回滚手册](../../docs/runbooks/rollback.md)。

## 输出与验收

```bash
go run ./tests/load summary -journal tmp/load.jsonl
go run ./tests/load verify -journal tmp/load.jsonl -run-id rt-load-demo -tenant-id "$TENANT_ID"
go run ./cmd/reconcile -tenant "$TENANT_ID" -since 1h
```

- `summary` 按阶段给出已确认订单数、已支付和已取消数、实际窗口时长与达成吞吐（`achieved_tps`）、HTTP 状态码分布，并统计交易成功率、HTTP 一次成功率、全部尝试成功率及各自的 P50 / P95 / P99 / Max 延迟（毫秒，最近秩法）。HTTP 指标是客户端收到 2xx 的比例，交易成功率以业务终态为准。每笔交易的所有尝试都归到它发起时的阶段。
- 网络错误和 5xx 最多总共尝试 4 次。重试沿用同一个订单幂等键、支付单和模拟渠道流水号。达到并发上限时记录本次未发出的交易为失败。运行结束后如有失败，`run` 返回非零，并保留日志。
- `verify` 只查询业务表，逐笔比对幂等键、订单号、终态、状态日志和支付回调。订单缺失、出现额外记录、重复支付或客户端未确认都使校验失败。
- `reconcile` 检查金额、库存和状态不变量。要求退出码为 0 且 `ERROR 0`。如果基线镜像不含 `/app/reconcile`，可在回滚后用含对账命令的目标镜像执行独立 Job。
