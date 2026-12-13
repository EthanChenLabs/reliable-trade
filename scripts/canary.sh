#!/usr/bin/env bash
# stable / canary 双版本按权重分流（网关：Gateway API HTTPRoute，见 ADR 0005）。
#
#   scripts/canary.sh status            权重、两组副本的镜像与就绪数
#   scripts/canary.sh start [IMAGE]     迁移后部署 server-canary（权重保持 0），镜像默认同 upgrade.sh
#   scripts/canary.sh weight N          canary 权重设为 N（0–100），stable 为 100-N
#   scripts/canary.sh abort             权重归 0，等待在途请求结束后把 canary 缩到 0
#   scripts/canary.sh promote           用 canary 的镜像执行 upgrade.sh（stable 与 worker），完成后权重归 0、canary 缩到 0
#
# stable 在整个过程中保持原副本数，随时能接回 100% 流量；canary 只影响 server，worker 仍是 stable 版本（#47）。
# start/promote 在目标版本的代码目录里运行（清单与 config.yaml 取自当前目录），与 upgrade.sh 相同。
# 环境变量：KUBE_CONTEXT、NAMESPACE；CANARY_REPLICAS（默认 1）；DRAIN_SECONDS（abort/promote 改权重后等待，默认 10）。
set -euo pipefail
# shellcheck source=scripts/lib/release.sh
source "$(dirname "$0")/lib/release.sh"

canary=server-canary

usage() { sed -n '2,15p' "$0" | sed 's/^# \{0,1\}//'; }

require_route() {
  route_exists ||
    die "没有 HTTPRoute $route_name。先按 deploy/k8s/README.md「网关与 canary」启用 Gateway API 后重新部署"
  local names
  names=$(k get httproute "$route_name" -o jsonpath='{.spec.rules[-1:].backendRefs[*].name}' 2>/dev/null) || true
  [[ $names == "server-stable server-canary" ]] ||
    die "HTTPRoute $route_name 最后一条规则的后端应为 [server-stable, server-canary]，实际为 [$names]，请检查是否被手动修改"
}

canary_ready() { k get deployment "$canary" -o go-template='{{or .status.availableReplicas 0}}' 2>/dev/null || echo 0; }

# 权重归 0 后等网关重新加载配置、已转发到 canary 的请求结束，再缩容。缩容本身也走 preStop + 摘流。
drain_canary() {
  route_set_canary_weight 0
  log "等待 ${DRAIN_SECONDS:-10}s，让网关生效并完成发往 canary 的在途请求"
  sleep "${DRAIN_SECONDS:-10}"
  if k get deployment "$canary" -o name >/dev/null 2>&1; then
    k scale deployment "$canary" --replicas=0 >/dev/null
    log "$canary 已缩到 0（保留 Deployment 以便查看历史）"
  fi
}

status() {
  require_route
  local w
  w=$(route_canary_weight)
  printf '权重      stable=%s canary=%s\n' "$((100 - w))" "$w"
  printf '%-14s %-8s %s\n' DEPLOYMENT READY IMAGE
  for d in server "$canary"; do
    if k get deployment "$d" -o name >/dev/null 2>&1; then
      printf '%-14s %-8s %s\n' "$d" \
        "$(k get deployment "$d" -o go-template='{{or .status.availableReplicas 0}}/{{.spec.replicas}}')" "$(image_of "$d")"
    fi
  done
}

cmd=${1:-}
case $cmd in
  status)
    status
    ;;
  start)
    if [[ -n ${2:-} ]]; then
      image=$2
    elif tag=$(git -C "$repo_root" describe --exact-match --tags --match 'v*' 2>/dev/null); then
      image=ghcr.io/ethanchenlabs/reliable-trade:$tag
    else
      image=ghcr.io/ethanchenlabs/reliable-trade:$(git -C "$repo_root" rev-parse HEAD)
    fi
    echo "context=$context namespace=$namespace canary 镜像=$image"
    require_installed
    require_route
    acquire_lock
    require_rollouts_settled
    require_schema_clean
    w=$(route_canary_weight)
    [[ $w == 0 ]] || die "canary 当前权重为 $w。先执行 scripts/canary.sh abort（或 weight 0）再部署新的 canary"
    [[ $image != "$(image_of server)" ]] || log "注意：canary 镜像与 stable 相同"
    IMAGE=$image TRACK=canary KUBE_CONTEXT=$context NAMESPACE=$namespace bash "$repo_root/deploy/k8s/deploy.sh"
    log "canary 已就绪，权重仍为 0。用 scripts/canary.sh weight N 逐步放量"
    ;;
  weight)
    n=${2:-}
    [[ $n =~ ^[0-9]+$ ]] && ((n <= 100)) || die "weight 需要 0–100 的整数"
    require_route
    acquire_lock
    if ((n > 0)); then
      ready=$(canary_ready)
      ((ready > 0)) || die "$canary 没有就绪副本，不能分配流量。先执行 scripts/canary.sh start"
      require_rollouts_settled
    fi
    route_set_canary_weight "$n"
    ;;
  abort)
    # 止损优先：即使另一个发布持有锁，也先把权重归 0（只改路由，不碰 stable 与 worker）；
    # 拿不到锁时不缩容 canary，避免与正在进行的 start/promote 冲突。
    require_route
    if k create configmap "$lock_name" --from-literal=holder="canary.sh abort pid $$" >/dev/null 2>&1; then
      lock_held=1
      trap release_lock EXIT
      drain_canary
    else
      route_set_canary_weight 0
      log "发布锁被占用（$(k get configmap "$lock_name" -o go-template='{{.data.holder}}' 2>/dev/null)），只把权重归 0，未缩容 $canary"
    fi
    status
    ;;
  promote)
    require_route
    k get deployment "$canary" -o name >/dev/null 2>&1 || die "没有 $canary"
    ((  $(canary_ready) > 0 )) || die "$canary 没有就绪副本，无可晋升的版本"
    image=$(image_of "$canary")
    log "晋升 $image：stable 与 worker 滚动更新到该镜像，期间权重不变"
    # upgrade.sh 自己持有发布锁；它失败时 canary 与权重保持原样，可再决定 abort 或回滚。
    NOTE=${NOTE:-"canary promote"} bash "$repo_root/scripts/upgrade.sh" "$image" || {
      rc=$?
      if ((rc == 2)); then
        echo "stable 已更新到 $image，但对账发现 ERROR 或未能运行。canary 未缩容，按 Runbook 判断后再执行 abort" >&2
      fi
      exit "$rc"
    }
    acquire_lock
    drain_canary
    status
    ;;
  -h|--help|"")
    usage
    ;;
  *)
    die "未知命令 $cmd（--help 查看用法）"
    ;;
esac
