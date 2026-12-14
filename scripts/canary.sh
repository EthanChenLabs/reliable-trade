#!/usr/bin/env bash
# stable / canary 按权重或按租户分流（见 ADR 0005、0006）。
#
#   scripts/canary.sh status            分流策略、两组副本的镜像与就绪数
#   scripts/canary.sh start [IMAGE]     迁移后部署 server-canary（权重保持 0），镜像默认同 upgrade.sh
#   scripts/canary.sh weight N          退出租户分流，canary 权重设为 N（0–100），stable 为 100-N
#   scripts/canary.sh tenant allowlist 1,2   白名单租户走 canary，其余走 stable
#   scripts/canary.sh tenant hash N          按租户哈希分配 N% 的桶到 canary（0–100）
#   scripts/canary.sh abort             全部流量切回 stable，等待在途请求结束后把 canary 缩到 0
#   scripts/canary.sh promote           用 canary 的镜像执行 upgrade.sh（stable 与 worker），完成后权重归 0、canary 缩到 0
#
# stable 在整个过程中保持原副本数，随时能接回 100% 流量；canary 只影响 server，worker 仍是 stable 版本（#47）。
# start/promote 在目标版本的代码目录里运行（清单与 config.yaml 取自当前目录），与 upgrade.sh 相同。
# 环境变量：KUBE_CONTEXT、NAMESPACE；CANARY_REPLICAS（默认 1）；DRAIN_SECONDS（切回 stable 后的摘流等待，默认 10）。
# TENANT_ROUTER_IMAGE 可指定租户路由镜像，默认与已就绪的 canary 相同。
set -euo pipefail
# shellcheck source=scripts/lib/release.sh
source "$(dirname "$0")/lib/release.sh"

canary=server-canary

usage() { sed -n '2,/^set /{/^set /!p;}' "$0" | sed 's/^# \{0,1\}//'; }

require_route() {
  route_exists ||
    die "没有 HTTPRoute $route_name。先按 deploy/k8s/README.md「网关与 canary」启用 Gateway API 后重新部署"
  route_load
}

canary_ready() { k get deployment "$canary" -o go-template='{{or .status.availableReplicas 0}}' 2>/dev/null || echo 0; }

require_canary_ready() {
  local ready
  ready=$(canary_ready)
  ((ready > 0)) || die "$canary 没有就绪副本，先执行 scripts/canary.sh start"
  require_rollouts_settled
}

# 网关切回 stable 后等待配置生效与在途请求结束，再缩容。缩容本身也走 preStop + 摘流。
drain_canary() {
  route_stop_canary
  route_wait_accepted
  log "等待 ${DRAIN_SECONDS:-10}s，让网关生效并完成发往 canary 的在途请求"
  sleep "${DRAIN_SECONDS:-10}"
  if k get deployment "$canary" -o name >/dev/null 2>&1; then
    k scale deployment "$canary" --replicas=0 >/dev/null
    log "$canary 已缩到 0（保留 Deployment 以便查看历史）"
  fi
}

status() {
  require_route
  if [[ -n $route_tenant ]]; then
    printf '租户分流  '
    k get deployment tenant-router -o go-template='{{range (index .spec.template.spec.containers 0).env}}{{if or (eq .name "RT_TENANT_ROUTING_MODE") (eq .name "RT_TENANT_ROUTING_VALUE")}}{{.value}} {{end}}{{end}}{{"\n"}}'
  else
    printf '权重      stable=%s canary=%s\n' "$route_stable" "$route_canary"
  fi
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
    if rollout_exists; then argo get rollout server; else status; fi
    ;;
  start)
    if rollout_exists; then
      shift
      exec bash "$repo_root/scripts/upgrade.sh" "$@"
    fi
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
    route_load
    [[ $route_canary == 0 && -z $route_tenant ]] || die "canary 正在接收流量，先执行 scripts/canary.sh abort（或 weight 0）"
    [[ $image != "$(image_of server)" ]] || log "注意：canary 镜像与 stable 相同"
    IMAGE=$image TRACK=canary KUBE_CONTEXT=$context NAMESPACE=$namespace bash "$repo_root/deploy/k8s/deploy.sh"
    log "canary 已就绪，权重仍为 0。用 scripts/canary.sh weight N 逐步放量"
    ;;
  weight)
    if rollout_exists; then die "公开路由由 Argo Rollouts 按阶段调整，请使用 status、promote 或 abort"; fi
    n=${2:-}
    [[ $n =~ ^[0-9]{1,3}$ ]] && ((10#$n <= 100)) || die "weight 需要 0–100 的整数"
    n=$((10#$n))
    require_route
    acquire_lock
    if ((n > 0)); then
      require_canary_ready
    fi
    route_refresh && route_set_canary_weight "$n" || die "路由已变化或更新失败，检查 status 后重试"
    ;;
  tenant)
    mode=${2:-}
    value=${3:-}
    [[ $# == 3 ]] || die "tenant 需要 allowlist <ID,ID> 或 hash <0–100>"
    case $mode in
      allowlist) [[ $value =~ ^[1-9][0-9]*(,[1-9][0-9]*)*$ ]] || die "allowlist 需要以逗号分隔的正整数租户 ID" ;;
      hash) [[ $value =~ ^[0-9]{1,3}$ ]] && ((10#$value <= 100)) || die "hash 需要 0–100 的整数" ;;
      *) die "tenant 需要 allowlist <ID,ID> 或 hash <0–100>" ;;
    esac
    if rollout_exists; then
      acquire_lock
      rollout_require_preview
      configure_tenant_router "$mode" "$value" "${TENANT_ROUTER_IMAGE:-$(image_of server)}" server:8080
      log "内部租户验证：kubectl -n $namespace port-forward service/tenant-router 18081:8080"
      exit 0
    fi
    require_route
    acquire_lock
    require_canary_ready
    if [[ -n $route_tenant ]]; then
      # 变更策略前先切回 stable。旧、新代理副本在滚动期间不会按不同策略接流量。
      route_refresh && route_set_canary_weight 0 || die "路由已变化或更新失败，检查 status 后重试"
      route_wait_accepted
      sleep "${DRAIN_SECONDS:-10}"
    fi
    configure_tenant_router "$mode" "$value" "${TENANT_ROUTER_IMAGE:-$(image_of "$canary")}" server-stable:8080
    route_refresh && route_set_tenant || die "路由已变化或更新失败，租户分流未启用，检查 status 后重试"
    log "已启用租户分流：$mode $value"
    ;;
  abort)
    if rollout_exists; then
      rollout_abort
      argo get rollout server
      exit 0
    fi
    # 止损优先：即使另一个发布持有锁，也把全部流量切回 stable；
    # 拿不到锁时不缩容 canary，避免与正在进行的 start/promote 冲突。
    require_route
    if k create configmap "$lock_name" --from-literal=holder="canary.sh abort pid $$" >/dev/null 2>&1; then
      lock_held=1
      trap release_lock EXIT
      drain_canary
    else
      route_stop_canary
      log "发布锁被占用（$(k get configmap "$lock_name" -o go-template='{{.data.holder}}' 2>/dev/null)），已切回 stable，未缩容 $canary"
    fi
    status
    ;;
  promote)
    if rollout_exists; then
      acquire_lock
      rollout_require_preview
      rollout_stop_preview
      rollout_require_preview
      argo promote server
      log "已开启按指标推进的公开灰度。Rollout 健康后运行 scripts/upgrade.sh --finish 更新 worker 并对账"
      exit 0
    fi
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
