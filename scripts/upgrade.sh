#!/usr/bin/env bash
# 升级到指定镜像：前置检查 → 记录当前版本 → deploy.sh（迁移 Job + 滚动更新）→ 对账 → 保存发布记录。
#
#   scripts/upgrade.sh [IMAGE]
#   scripts/upgrade.sh --enable-rollouts   将现有 stable 迁至 Argo Rollouts
#   scripts/upgrade.sh --finish            Rollout 健康后更新 worker、保存记录并对账
#
# 在目标版本的代码目录里运行（git switch --detach v0.2.1），因为清单与 config.yaml 取自当前目录。
# IMAGE 默认与 deploy.sh 相同：当前提交有 v* 标签时用标签，否则用完整提交 SHA。
# 环境变量：KUBE_CONTEXT、NAMESPACE、TRADE_CONFIG_FILE 同 deploy.sh。NOTE 写入发布记录。
#           SKIP_RECONCILE=1 跳过发布后对账；RECONCILE_IMAGE 指定对账所用镜像（默认为新镜像）。
# 退出码：0 成功；1 前置检查或发布失败；2 发布完成但对账发现 ERROR（按 Runbook 判断是否回滚）。
# 详见 docs/runbooks/rollback.md。
set -euo pipefail
# shellcheck source=scripts/lib/release.sh
source "$(dirname "$0")/lib/release.sh"

case ${1:-} in
  --enable-rollouts) rollout_enable; exit 0 ;;
  --finish)
    rollout_exists || die "没有待完成的 server Rollout"
    acquire_lock
    rollout_wait
    image=$(image_of server)
    update_deployment worker "$image" "$(current_config)" "promote $image"
    last=$(latest_record)
    if [[ -z $last ]] || ! matches_record "$last"; then
      rec=$(save_record upgrade "${NOTE:-argo rollout}")
      log "已保存发布记录 $rec"
    fi
    rc=0
    run_reconcile "${RECONCILE_IMAGE:-$image}" || rc=$?
    if ((rc != 0)); then
      echo "发布已完成，对账发现 ERROR 或未能运行，见回滚 Runbook" >&2
      exit 2
    fi
    log "升级完成：$image"
    exit 0
    ;;
esac

if [[ ${1:-} == -h || ${1:-} == --help ]]; then
  sed -n '2,12p' "$0" | sed 's/^# \{0,1\}//'
  exit 0
fi
if [[ -n ${1:-} ]]; then
  image=$1
elif tag=$(git -C "$repo_root" describe --exact-match --tags --match 'v*' 2>/dev/null); then
  image=ghcr.io/ethanchenlabs/reliable-trade:$tag
else
  image=ghcr.io/ethanchenlabs/reliable-trade:$(git -C "$repo_root" rev-parse HEAD)
fi
echo "context=$context namespace=$namespace 目标镜像=$image"

step "1/5 前置检查"
require_installed
acquire_lock
require_rollouts_settled
require_schema_clean
from=$(current_image)
[[ -n $from ]] || die "server 与 worker 镜像不一致（$(image_of server) / $(image_of worker)），先用 scripts/rollback.sh 恢复到一致版本"
from_config=$(current_config)
read -r schema_before _ < <(schema_state)
log "当前镜像 $from，配置 $from_config，迁移版本 $schema_before"
if [[ $from == "$image" ]]; then
  log "目标镜像与当前相同，将只更新配置与清单"
fi

step "2/5 记录升级前版本（回滚目标）"
last=$(latest_record)
if [[ -n $last ]] && matches_record "$last"; then
  log "当前状态与发布记录 $last 一致，作为回滚目标"
else
  last=$(save_record baseline "upgrade.sh 升级前的运行状态")
  log "已保存升级前状态 $last"
fi

step "3/5 迁移与滚动更新（deploy/k8s/deploy.sh）"
if rollout_exists; then
  rollout_analysis_manifest
  IMAGE=$image TRACK=rollout KUBE_CONTEXT=$context NAMESPACE=$namespace bash "$repo_root/deploy/k8s/deploy.sh"
  log "server Rollout 已提交。用 scripts/canary.sh status 查看，内部验证后用 scripts/canary.sh promote 开始自动灰度"
  exit 0
fi
if ! IMAGE=$image KUBE_CONTEXT=$context NAMESPACE=$namespace bash "$repo_root/deploy/k8s/deploy.sh"; then
  if [[ $(image_of server) == "$from" && $(image_of worker) == "$from" &&
        $(deployed_config server) == "$from_config" && $(deployed_config worker) == "$from_config" ]]; then
    echo "升级失败，应用仍是 $from + $from_config（迁移或配置校验失败时不会改动应用）。查看上方日志；迁移失败的处理见 Runbook。" >&2
  else
    echo "升级失败，应用处于部分发布状态：" >&2
    echo "  server=$(image_of server) $(deployed_config server)" >&2
    echo "  worker=$(image_of worker) $(deployed_config worker)" >&2
    echo "旧副本仍引用 $from_config，即使重启也加载旧配置，可以在排查后再回滚。" >&2
    echo "回滚：scripts/rollback.sh（目标为 $last：$from + $from_config）" >&2
  fi
  exit 1
fi

step "4/5 保存发布记录"
read -r schema_after _ < <(schema_state)
rec=$(save_record upgrade "${NOTE:-}")
log "已保存 $rec：$image，迁移版本 $schema_before → $schema_after"

step "5/5 发布后对账"
set +e
run_reconcile "${RECONCILE_IMAGE:-$image}"
rc=$?
set -e
case $rc in
  0) log "升级完成：$from → $image" ;;
  2) echo "对账发现 ERROR。按 Runbook 判断是否执行 scripts/rollback.sh（回到 $last）" >&2; exit 2 ;;
  *) echo "升级已完成，但对账未能运行，请手动执行对账（见 Runbook）" >&2; exit 2 ;;
esac
