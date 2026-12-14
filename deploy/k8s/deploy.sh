#!/usr/bin/env bash
# 单节点实验环境。只操作选定的上下文和命名空间。
#   TRACK=stable（默认）：迁移 → Service / 网关路由 → 滚动更新 server、worker。
#   TRACK=canary：迁移 → 把 server.yaml 渲染为 server-canary（CANARY_REPLICAS 个副本）并等待就绪，不动 stable 与 worker，
#                 也不改网关权重；由 scripts/canary.sh start 调用。
#   TRACK=rollout：跑迁移后更新已经启用的 Argo Rollout，worker 由 upgrade.sh --finish 更新。
#   TRADE_CONFIG_FILE：指定版本化应用配置的清单，默认使用 deploy/k8s/config.yaml。
set -euo pipefail
config_file=${TRADE_CONFIG_FILE:-$(dirname "$0")/config.yaml}
[[ $config_file == /* ]] || config_file="$PWD/$config_file"
if [[ ! -r $config_file ]]; then
  printf '无法读取应用配置清单 %s\n' "$config_file" >&2
  exit 1
fi
cd "$(dirname "$0")"
context=${KUBE_CONTEXT:-$(kubectl config current-context)}
namespace=${NAMESPACE:-reliable-trade}
image=${IMAGE:-ghcr.io/ethanchenlabs/reliable-trade:$(git rev-parse HEAD)}
track=${TRACK:-stable}
case $track in stable|canary|rollout) ;; *) echo "TRACK 只能是 stable、canary 或 rollout" >&2; exit 1 ;; esac
echo "context=$context namespace=$namespace image=$image track=$track"
k() { kubectl --context "$context" --namespace "$namespace" "$@"; }
# shellcheck source=../../scripts/lib/config.sh
source ../../scripts/lib/config.sh
if rollout_exists; then
  [[ $track == rollout ]] || { echo "server 已由 Argo Rollouts 管理，请使用 scripts/upgrade.sh" >&2; exit 1; }
elif [[ $track == rollout ]]; then
  echo "先用 scripts/upgrade.sh --enable-rollouts 初始化 Rollout" >&2
  exit 1
fi

existing=$(k get namespace "$namespace" --ignore-not-found -o name)
if [[ -z $existing ]]; then
  k create namespace "$namespace"
fi

# GHCR 的只读拉取凭据由操作者预先设置。预载本地镜像时无需仓库凭据。
pull_secrets='[]'
if [[ "$image" == ghcr.io/* ]]; then
  if ! k get secret ghcr -o name >/dev/null; then
    echo "请先在 $namespace 配置 ghcr 拉取凭据，见 deploy/k8s/README.md" >&2
    exit 1
  fi
  pull_secrets='[{name: ghcr}]'
fi
k apply -f - <<EOF
apiVersion: v1
kind: ServiceAccount
metadata:
  name: trade
automountServiceAccountToken: false
imagePullSecrets: $pull_secrets
EOF

# 首次安装才生成，防止重跑时与 PVC 中的 MySQL / RabbitMQ 凭据不一致。
existing=$(k get secret trade-secrets --ignore-not-found -o name)
if [[ -z $existing ]]; then
  secret_yaml=""
  while IFS= read -r line; do
    if [[ "$line" == *": example-"* ]]; then
      value=$(openssl rand -hex 32)
      line="${line%%:*}: '$value'"
    fi
    secret_yaml+="$line"$'\n'
  done < secret.example.yaml
  k create -f - <<< "$secret_yaml"
  unset secret_yaml line value
fi

k apply -f middleware/
for dep in mysql redis rabbitmq; do
  k rollout status "statefulset/$dep" --timeout=300s
done

# 配置按内容命名（trade-config-<hash>，见 scripts/lib/config.sh）。新建一份不可变 ConfigMap 不影响运行中的 Pod，
# 旧 ReplicaSet 继续引用旧配置；迁移 Job 先用新配置启动一次，配置无法通过校验时在改动应用之前失败。
config_tmp=$(mktemp)
config_env_of_file "$config_file" >"$config_tmp"
config=$(ensure_config "$config_tmp")
rm -f "$config_tmp"
echo "配置 $config"

# 网关（ADR 0005）：集群已启用 Gateway API 的 Traefik（GatewayClass $GATEWAY_CLASS）时应用 Gateway，
# 路由只在不存在时创建，保留 scripts/canary.sh 调整过的权重。未启用时跳过，集群内仍可经 Service server 访问。
apply_gateway() {
  local class=${GATEWAY_CLASS:-traefik}
  if ! kubectl --context "$context" get gatewayclass "$class" -o name >/dev/null 2>&1; then
    echo "未找到 GatewayClass $class，跳过网关。启用方法见 deploy/k8s/README.md「网关与 canary」" >&2
    return 0
  fi
  k patch --local -f gateway/gateway.yaml --type merge -o yaml -p "{\"spec\":{\"gatewayClassName\":\"$class\"}}" | k apply -f -
  if ! k get httproute server -o name >/dev/null 2>&1; then
    k create -f gateway/httproute.yaml
  fi
}

# 使用 generateName 保留各次迁移的结果。失败时不更改运行中的应用。
render() { k set image --local -f "$1.yaml" "*=$image" -o yaml | k patch --local -f - -o yaml -p "$2"; }
job=$(render migrate "$(config_patch migrate "$config")" | k create -f - -o name)
echo "迁移任务 $job"
deadline=$((SECONDS + 210))
until k wait --for=condition=complete "$job" --timeout=5s 2>/dev/null; do
  failed=$(k get "$job" -o jsonpath='{.status.conditions[?(@.type=="Failed")].status}')
  if [[ $failed == True || $SECONDS -ge $deadline ]]; then
    echo "迁移失败或超时，停止发布（迁移 Job 使用新配置 $config，配置校验失败也会在这里停止）" >&2
    k describe "$job" >&2
    k logs "$job" >&2 || true
    exit 1
  fi
done
k logs "$job"

secret=$(k get secret trade-secrets -o jsonpath='{.metadata.resourceVersion}')
annotations="\"metadata\":{\"annotations\":{\"trade-secret-version\":\"$secret\"}}"
if [[ $track == rollout ]]; then
  render server "$(config_patch server "$config" "$annotations")" |
    k patch --local -f - --type json --patch-file rollouts/server.patch.json -o yaml | k apply -f -
  gc_configs
  exit 0
fi
k apply -f service.yaml
apply_gateway
if [[ $track == canary ]]; then
  # canary 与 stable 共用 server.yaml，只改名称、副本数和 app 标签（选择器不重叠，见 service.yaml）。
  canary_labels='{"app":"trade-server-canary","track":"canary"}'
  render server "$(config_patch server "$config" "\"metadata\":{\"labels\":$canary_labels,\"annotations\":{\"trade-secret-version\":\"$secret\"}}")" |
    k patch --local -f - --type merge -o yaml -p "{\"metadata\":{\"name\":\"server-canary\",\"labels\":{\"track\":\"canary\"}},\"spec\":{\"replicas\":${CANARY_REPLICAS:-1},\"selector\":{\"matchLabels\":{\"app\":\"trade-server-canary\"}}}}" |
    k apply -f -
  k rollout status deployment/server-canary --timeout="${ROLLOUT_TIMEOUT:-300s}"
  gc_configs
  k get pods -l 'app in (trade-server,trade-server-canary)'
  exit 0
fi
for component in server worker; do
  # 配置名变化本身就会触发滚动更新；Secret 仍是共享的，用注解记录其版本以便轮换后重建 Pod。
  render "$component" "$(config_patch "$component" "$config" "$annotations")" |
    k apply -f -
  k rollout status "deployment/$component" --timeout="${ROLLOUT_TIMEOUT:-300s}"
done
gc_configs
k get pods,services
