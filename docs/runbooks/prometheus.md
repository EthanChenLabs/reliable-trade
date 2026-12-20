# Runbook：集群内 Prometheus 与灰度阈值

在 K3s 实验命名空间内部署单副本 Prometheus，抓取 server、worker 指标，按 `version` 计算灰度判定所需的 5xx 比例、P99、下单成功率和样本量。阈值取自计划 §06 的初始值（待验证）。后续 Argo Rollouts 的 AnalysisTemplate（#48）直接查询这里的记录规则。

指标本身的定义见 [docs/architecture/metrics.md](../architecture/metrics.md)。

## 部署

先按 [deploy/k8s/README.md](../../deploy/k8s/README.md) 部署应用，再在仓库根目录执行：

```bash
kubectl apply -k deploy/k8s/observability
kubectl -n reliable-trade rollout status deployment/prometheus
kubectl -n reliable-trade port-forward service/prometheus 19090:9090
```

浏览器打开 <http://127.0.0.1:19090>：`Status → Target health` 应看到每个 server Pod 一个 `trade-server` 目标（`:9090`）、每个 worker Pod 一个 `trade-worker` 目标（`:8081`），状态均为 UP；`Alerts` 页列出六条告警规则。

可选看板（Grafana，镜像约 500 MB 压缩体积，首次拉取较慢）：

```bash
kubectl apply -k deploy/k8s/observability/grafana
kubectl -n reliable-trade port-forward service/grafana 13000:3000
```

打开 <http://127.0.0.1:13000> 即为预置的「reliable-trade 灰度分析」看板。匿名用户只有 Viewer 权限，看板不能在界面上修改；改 `deploy/k8s/observability/grafana/reliable-trade-canary.json` 后重新 `apply -k`。不部署 Grafana 时，用 Prometheus 查询页（`Query` 标签，切换到 Graph）执行下文的查询即可。

- 命名空间写在两个 `kustomization.yaml` 的 `namespace` 字段，换命名空间时一起改。
- 只申请本命名空间内 Pod 的只读权限（Role，不用 ClusterRole），只发现本命名空间的目标。
- 规则或抓取配置改动后重新 `apply -k`：ConfigMap 名称带内容哈希，Deployment 会重建 Pod 加载新配置。Prometheus 使用 `Recreate` 策略，重建期间有几十秒不抓取，记录规则在 5 分钟窗口内会自然平滑。
- 数据保存在 2 GiB PVC 中，保留 3 天或 1.5 GiB。删除 PVC 即清空历史。

### 资源占用

| 组件 | requests | limits | 存储 |
| --- | --- | --- | --- |
| Prometheus | 100m / 256Mi | 500m / 512Mi | PVC 2 GiB |
| Grafana（可选） | 50m / 128Mi | 500m / 384Mi | emptyDir |

在默认部署（2 个 server、1 个 worker、15 秒抓取间隔）下，活跃时间序列约两千条，实测内存远低于上限，4 核 8G 实验环境足够。

## 抓取

- `trade-server`：Pod 标签 `app=trade-server` 或 `app=trade-server-canary`（#45 网关方案的金丝雀 Deployment）且容器端口名为 `metrics` 的端口。
- `trade-worker`：Pod 标签 `app=trade-worker` 且容器端口名为 `http`（探针端口兼做 `/metrics`）。
- 只抓 `Running` 阶段的 Pod，不看 readiness：摘流中的 Pod 仍在处理请求，它的数据也计入。
- 目标标签：`pod`、`app`；Pod 上若有 `track`（stable / canary）或 Argo Rollouts 的 `rollouts-pod-template-hash` 标签，会一并带上，便于排查。规则只按指标自带的 `version` 标签区分版本，不依赖这两个标签。

新增应用组件时，按端口名约定命名，或在 `prometheus.yml` 中加一个抓取任务。

## 记录规则

规则在 [deploy/k8s/observability/reliable-trade.rules.yml](../../deploy/k8s/observability/reliable-trade.rules.yml)。核心规则每个都有 `1m` 和 `5m` 两个窗口，下表以 `5m` 为例。全部只按 `version` 聚合。

| 规则 | 含义 |
| --- | --- |
| `version:rt_http_requests:rate5m` | 每秒请求数 |
| `version:rt_http_5xx_ratio:rate5m` | 5xx 比例（没有 5xx 时为 0，不是空） |
| `version:rt_http_request_duration_seconds:p99_rate5m` | P99 延迟（秒） |
| `version:rt_order_create_success_ratio:rate5m` | 下单成功率 = `success / (success + error)`，不含幂等重放和 4xx 业务拒绝 |
| `version:*_baseline:*` | 同一指标在**除该版本外所有版本**上的合计值，作为基线。只有一个版本在跑时不存在 |
| `version:rt_http_requests:increase5m` / `version:rt_order_create_samples:increase5m` | 5 分钟样本量：请求数 / 下单数（成功 + 5xx） |
| `version:rt_analysis_sample_sufficient:5m` | 5 分钟内请求 ≥ 100 且下单 ≥ 30 时为 1，否则为 0 |

用“其他版本”作基线，Prometheus 不需要知道哪个是稳定版：金丝雀的基线就是稳定版；稳定版的基线是金丝雀，但稳定版不会因此误报（见下文各阈值的方向）。Argo Rollouts 接入后可在 AnalysisTemplate 里直接写 `version="{{args.canary-version}}"`。

## 告警阈值（计划 §06 初始值）

| 告警 | 条件（持续 2 分钟） | 样本门槛 |
| --- | --- | --- |
| `RTVersionHigh5xxRatio` | 5xx 比例 > 1% | 请求 ≥ 100 / 5m |
| `RTVersionP99Regression` | P99 > 基线 × 2，且 P99 > 50ms | 请求 ≥ 100 / 5m |
| `RTVersionOrderSuccessDrop` | 下单成功率 < 基线 − 1 个百分点 | 下单 ≥ 30 / 5m |
| `RTScrapeTargetDown` | server / worker 抓取失败（1 分钟） | — |
| `RTRedisDegraded` | `rt_redis_available{component="server"} == 0`（1 分钟，warning，不触发灰度中止） | — |
| `RTMQDeadLetters` | `increase(rt_mq_consumed_total{result="dlq"}[5m]) > 0`（1 分钟，warning） | — |

- 5xx 阈值是绝对值，对每个版本都生效，普通滚动更新（无金丝雀）时同样有效。
- P99 与成功率是相对阈值，只在两个及以上版本同时运行时判定。50ms 下限避免在毫秒级延迟上因直方图分桶（5ms、10ms、25ms、50ms…）造成误报。
- 样本门槛只用于告警。按计划 §06，“低样本量不得自动判定发布成功”：分析步骤应先检查 `version:rt_analysis_sample_sufficient:5m == 1`，样本不足时不判成功（继续等待或判为不确定），而不是因为没有告警就放行。
- 当前没有部署 Alertmanager，告警只在 Prometheus 的 `Alerts` 页和看板顶部表格中显示，不会主动通知。
- 阈值均为初始值，演练（#49）后按实测结果调整，改动写入 CHANGELOG。

## 常用查询

```promql
# 正在运行的版本与各自流量
version:rt_http_requests:rate1m

# 金丝雀 v2 的三项判定值与基线
version:rt_http_5xx_ratio:rate5m{version="v2"}
version:rt_http_request_duration_seconds:p99_rate5m{version="v2"}
version:rt_http_request_duration_seconds_baseline:p99_rate5m{version="v2"}
version:rt_order_create_success_ratio:rate5m{version="v2"}
version:rt_order_create_success_ratio_baseline:rate5m{version="v2"}

# 样本是否足够
version:rt_analysis_sample_sufficient:5m

# 当前 pending / firing 的告警
ALERTS{alertname=~"RT.*"}
```

## 修改规则

规则单元测试在 [deploy/k8s/observability/rules_test.yml](../../deploy/k8s/observability/rules_test.yml)，CI 用 `promtool` 检查配置并运行测试。本地验证（无需安装 Prometheus）：

```bash
cd deploy/k8s/observability
docker run --rm -v "$PWD:/w" -w /w --entrypoint promtool prom/prometheus:v3.17.0 check config prometheus.yml
docker run --rm -v "$PWD:/w" -w /w --entrypoint promtool prom/prometheus:v3.17.0 test rules rules_test.yml
```

## 验证记录

2026-12-13 在单节点 K3s（v1.35）上验证：`v1-stable` 两个 server 副本 + 注入故障的 `v2-canary` 一个副本（下单前固定加 300ms，5% 返回 500 `INTERNAL`；补丁仅演练用，未提交），三者同属 `server` Service，集群内运行 `tests/load` 客户端持续下单。

- 抓取：3 个 server 目标（含带 `track=canary` 的金丝雀）和 1 个 worker 目标均为 UP；33 条规则健康。
- 金丝雀接入约 6 分钟后的 5 分钟窗口值：

  | | v1-stable | v2-canary |
  | --- | --- | --- |
  | 5xx 比例 | 0 | 1.47% |
  | P99 | 10ms | 493ms（基线 10ms） |
  | 下单成功率 | 100% | 96.0%（基线 100%） |
  | 5 分钟下单样本 | 3037 | 253 |

- 三条阈值告警只对 `v2-canary` 触发（pending 2 分钟后 firing），`v1-stable` 没有误报，尽管它的“基线”是有故障的金丝雀。删除金丝雀后告警随序列消失而解除。
- 资源：约 1650 条活跃序列；Prometheus RSS 约 120 MiB，Grafana RSS 约 380 MiB（据此把 Grafana 内存上限设为 512Mi）。

观察：负载客户端复用 keep-alive 连接，ClusterIP Service 按连接而非按请求分配，金丝雀接入后已建立的连接仍全部落在旧 Pod 上，需要新建连接才会分到流量。Pod 数量比例不等于流量比例，按权重分流要靠网关（#45）。
