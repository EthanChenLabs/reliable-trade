#!/usr/bin/env bash
# 单节点实验环境。只操作选定的上下文和命名空间。
set -euo pipefail
cd "$(dirname "$0")"
context=${KUBE_CONTEXT:-$(kubectl config current-context)}
namespace=${NAMESPACE:-reliable-trade}
image=${IMAGE:-ghcr.io/ethanchenlabs/reliable-trade:$(git rev-parse HEAD)}
echo "context=$context namespace=$namespace image=$image"
k() { kubectl --context "$context" --namespace "$namespace" "$@"; }
# shellcheck source=../../scripts/lib/config.sh
source ../../scripts/lib/config.sh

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
config_env_of_file config.yaml >"$config_tmp"
config=$(ensure_config "$config_tmp")
rm -f "$config_tmp"
echo "配置 $config"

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

k apply -f service.yaml
secret=$(k get secret trade-secrets -o jsonpath='{.metadata.resourceVersion}')
for component in server worker; do
  # 配置名变化本身就会触发滚动更新；Secret 仍是共享的，用注解记录其版本以便轮换后重建 Pod。
  render "$component" "$(config_patch "$component" "$config" "\"metadata\":{\"annotations\":{\"trade-secret-version\":\"$secret\"}}")" |
    k apply -f -
  k rollout status "deployment/$component" --timeout="${ROLLOUT_TIMEOUT:-300s}"
done
gc_configs
k get pods,services
