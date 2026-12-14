#!/usr/bin/env bash
# 手动回滚：把 Pod 模板切回某条发布记录的「镜像 + 配置（trade-config-<hash>）」。数据库迁移不回退。
#
#   scripts/rollback.sh                    回到上一个已知良好版本（见下）
#   scripts/rollback.sh --to RECORD        回到指定发布记录（名称见 --list）
#   scripts/rollback.sh --image IMAGE      无可用记录时：只换镜像，保留当前配置
#   scripts/rollback.sh --list             列出发布记录
#   选项：-y/--yes 不询问确认；--force 接管遗留的发布锁
#
# 默认目标：从新到旧第一条与当前运行状态（镜像 + 配置）不同的记录。升级中途失败或有人手动改过时
# 即最新记录；正常情况下是上一个版本。连续执行两次会在两个版本间来回切换，与 kubectl rollout undo 相同。
# 环境变量：KUBE_CONTEXT、NAMESPACE；SKIP_RECONCILE=1；RECONCILE_IMAGE（默认用回滚前的镜像对账，
#           因为数据库仍是新结构；回滚前的镜像不可用时自动改用目标镜像）。
# 退出码：0 成功；1 失败；2 回滚完成但对账发现 ERROR 或未能运行。详见 docs/runbooks/rollback.md。
set -euo pipefail
# shellcheck source=scripts/lib/release.sh
source "$(dirname "$0")/lib/release.sh"

target_record="" target_image="" yes="" force=""
while [[ $# -gt 0 ]]; do
  case $1 in
    --list) print_records; exit 0 ;;
    --to) target_record=${2:?--to 需要记录名}; shift 2 ;;
    --image) target_image=${2:?--image 需要镜像}; shift 2 ;;
    -y|--yes) yes=1; shift ;;
    --force) force=force; shift ;;
    -h|--help) sed -n '2,16p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) die "未知参数 $1（--help 查看用法）" ;;
  esac
done
echo "context=$context namespace=$namespace"
require_installed

server_now=$(image_of server)
worker_now=$(image_of worker)
if [[ -z $target_image ]]; then
  if [[ -z $target_record ]]; then
    mapfile -t records < <(record_names)
    [[ ${#records[@]} -gt 0 ]] || die "没有发布记录。用 --image <稳定镜像> 回滚，或按 Runbook 使用 kubectl rollout undo"
    # 从新到旧找第一条与当前运行状态（镜像 + 配置）不同的记录。
    for ((i = ${#records[@]} - 1; i >= 0; i--)); do
      if ! matches_record "${records[i]}"; then
        target_record=${records[i]}
        break
      fi
    done
    [[ -n $target_record ]] || die "所有发布记录都与当前运行状态一致，没有可回滚的版本"
  fi
  [[ $(k get configmap "$target_record" -o go-template='{{index .metadata.labels "trade-release"}}' 2>/dev/null) == record ]] ||
    die "找不到发布记录 $target_record（--list 查看）"
  target_image=$(record_field "$target_record" image)
  target_schema=$(record_field "$target_record" schema)
fi

read -r schema_now dirty < <(schema_state)
cat <<PLAN

回滚计划
  当前镜像    server=$server_now
              worker=$worker_now
  目标        ${target_record:-（无记录，只换镜像）}
  目标镜像    $target_image
  配置        $([[ -n $target_record ]] && echo "切回记录中的配置 $(record_field "$target_record" config.env | config_name_of_env)" || echo "保持当前配置（server 与 worker 不同时取 worker 的）")
  数据库      迁移版本 $schema_now$([[ -n ${target_schema:-} ]] && echo "（目标版本发布时为 $target_schema）")，不回退
PLAN
if [[ -z $yes ]]; then
  read -rp "确认执行回滚？[y/N] " answer
  [[ $answer == y || $answer == Y ]] || die "已取消"
fi

step "1/5 停止扩量"
acquire_lock "$force"
# 灰度进行中时先把流量全部切回 stable，canary 副本保留，事后用 scripts/canary.sh abort 缩容。
if rollout_exists; then
  rollout_abort
elif route_exists; then
  route_load
  if [[ $route_canary != 0 || -n $route_tenant ]]; then
    route_stop_canary
    log "已把全部流量切回 stable。canary 副本保留，确认后执行 scripts/canary.sh abort"
  fi
fi
# 有 HPA 时先确认它不会在回滚过程中扩容新版本。
if [[ -n $(k get hpa -o name 2>/dev/null) ]]; then
  log "注意：命名空间里存在 HPA，回滚期间副本数可能变化：$(k get hpa -o name | tr '\n' ' ')"
fi
for c in "${components[@]}"; do
  if [[ $(workload_kind "$c") == rollout ]]; then continue; fi
  if [[ $(k get deployment "$c" -o go-template='{{if .spec.paused}}true{{end}}') == true ]]; then
    log "deployment/$c 处于暂停状态，恢复后才能回滚"
    k rollout resume "deployment/$c" >/dev/null
  fi
done
log "已持有发布锁，其他升级 / 回滚不会并发执行"

step "2/5 检查数据库兼容性"
if [[ $dirty != 0 ]]; then
  die "迁移版本 $schema_now 处于 dirty 状态。先按 Runbook「迁移失败」修复；回滚镜像不能解决半完成的迁移"
fi
if [[ -n ${target_schema:-} && $schema_now -gt $target_schema ]]; then
  extra=$((target_schema + 1))
  [[ $extra == "$schema_now" ]] || extra="$extra…$schema_now"
  log "数据库比目标版本多出迁移 $extra，保留不回退。"
  log "这些迁移按 Expand 规则编写（只增不删），旧版本代码可以继续读写（见 Runbook「迁移兼容规则」）"
else
  log "迁移版本 $schema_now，与目标版本一致"
fi

step "3/5 准备配置"
# 不改写任何 ConfigMap：按记录内容找到（或在被回收后重建）同名的不可变配置，下一步把模板指向它。
if [[ -n $target_record ]]; then
  tmp=$(mktemp)
  record_field "$target_record" config.env >"$tmp"
  target_config=$(ensure_config "$tmp") || die "无法准备 $target_record 的配置"
  rm -f "$tmp"
  log "使用 $target_record 的配置 $target_config"
else
  target_config=$(current_config)
  worker_config=$(deployed_config worker)
  if [[ $worker_config != "$target_config" ]]; then
    # 部分发布：server 先滚动，worker 还引用升级前的配置。
    target_config=$worker_config
  fi
  log "无记录，保持当前配置 $target_config"
fi

step "4/5 回退镜像与配置并滚动更新"
target_revision=""
if [[ -n $target_record ]] && rollout_exists; then target_revision=$(record_field "$target_record" rollout-revision); fi
rollout_image "$target_image" "$target_config" "rollback to $target_image (${target_record:-image})" "$target_revision"
rec=$(save_record rollback "rollback from $server_now")
log "已保存发布记录 $rec"

step "5/5 回滚后对账"
reconcile_image=${RECONCILE_IMAGE:-$server_now}
set +e
run_reconcile "$reconcile_image"
rc=$?
if [[ $rc == 3 && -z ${RECONCILE_IMAGE:-} && $reconcile_image != "$target_image" ]]; then
  log "改用目标镜像对账"
  run_reconcile "$target_image"
  rc=$?
fi
set -e
case $rc in
  0) log "回滚完成：$server_now → $target_image" ;;
  2) echo "回滚已完成，但对账发现 ERROR：按 Runbook「数据修复」处理，不要整库回退" >&2; exit 2 ;;
  *) echo "回滚已完成，但对账未能运行，请手动执行（见 Runbook）" >&2; exit 2 ;;
esac
