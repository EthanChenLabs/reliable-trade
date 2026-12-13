#!/usr/bin/env bash
# Generate and reconcile demo trades in a local Compose or K3s lab.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"

case ${1:-} in
  compose)
    # Use a separate Compose project so its containers and data volumes are isolated.
    project=${DEMO_COMPOSE_PROJECT:-reliable-trade-demo}
    compose=(docker compose -p "$project" --env-file configs/demo.compose.env.example -f deploy/compose/docker-compose.yml)
    "${compose[@]}" build migrate
    "${compose[@]}" up -d --no-build
    "${compose[@]}" --profile demo run --rm --no-deps demo
    ;;
  k8s)
    context=${KUBE_CONTEXT:-$(kubectl config current-context)}
    ns=${NAMESPACE:-reliable-trade}
    k() { kubectl --context "$context" --namespace "$ns" "$@"; }

    image=$(k get deployment server -o jsonpath='{.spec.template.spec.containers[?(@.name=="server")].image}')
    if [[ -z $image ]]; then
      echo "部署缺少 server 镜像，请先安装包含 /app/demo 的实验版本" >&2
      exit 1
    fi
    echo "context=$context namespace=$ns image=$image"
    # 配置随版本命名（trade-config-<hash>），沿用 server 当前引用的那一份。
    config=$(k get deployment server -o jsonpath='{.spec.template.spec.containers[?(@.name=="server")].envFrom[0].configMapRef.name}')
    job=$(k set image --local -f configs/demo.k8s.yaml "demo=$image" -o yaml |
      k patch --local -f - -o yaml \
        -p "{\"spec\":{\"template\":{\"spec\":{\"containers\":[{\"name\":\"demo\",\"envFrom\":[{\"configMapRef\":{\"name\":\"${config:-trade-config}\"}}]}]}}}}" |
      k create -f - -o name)
    echo "演示任务 $job"
    deadline=$((SECONDS + 165))
    until k wait --for=condition=complete "$job" --timeout=5s >/dev/null 2>&1; do
      failed=$(k get "$job" -o jsonpath='{.status.conditions[?(@.type=="Failed")].status}')
      if [[ $failed == True || $SECONDS -ge $deadline ]]; then
        k describe "$job" >&2
        k logs "$job" >&2 || true
        exit 1
      fi
    done
    k logs "$job"
    ;;
  *)
    echo "用法: bash scripts/demo.sh compose | k8s" >&2
    exit 1
    ;;
esac
