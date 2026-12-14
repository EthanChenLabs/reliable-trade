# shellcheck shell=bash
# upgrade.sh / rollback.sh 的公共函数。只在被 source 时使用。
#
# 发布记录：每次升级、回滚成功后，在命名空间里保存一个带 trade-release=record 标签的 ConfigMap，
# 内容是当时运行的镜像、引用的配置名（trade-config-<hash>）及其全量内容、数据库迁移版本。回滚靠它把 Pod 模板
# 切回「镜像 + 配置名」；配置已被回收时按记录内容重建，内容相同则名称相同（见 scripts/lib/config.sh）。
# Secret 不进记录（不轮换密钥就不会变化，且不应复制到别处）。

repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
context=${KUBE_CONTEXT:-$(kubectl config current-context)}
namespace=${NAMESPACE:-reliable-trade}
components=(server worker)
records_keep=${RELEASE_RECORDS_KEEP:-20}

k() { kubectl --context "$context" --namespace "$namespace" "$@"; }
# shellcheck source=scripts/lib/config.sh
source "$repo_root/scripts/lib/config.sh"
log() { printf '[%s] %s\n' "$(date -u +%H:%M:%S)" "$*"; }
step() { printf '\n[%s] ==> %s\n' "$(date -u +%H:%M:%S)" "$*"; }
die() { printf '错误：%s\n' "$*" >&2; exit 1; }

# 发布锁：同一命名空间同时只允许一个升级或回滚。ConfigMap 创建是原子的。
lock_name=trade-release-lock
lock_held=""
acquire_lock() {
  local force=${1:-}
  local holder
  holder="$(basename "$0") by ${USER:-unknown}@$(hostname) pid $$ at $(date -u +%FT%TZ)"
  if ! k create configmap "$lock_name" --from-literal=holder="$holder" >/dev/null 2>&1; then
    local other
    other=$(k get configmap "$lock_name" -o go-template='{{.data.holder}}' 2>/dev/null || true)
    if [[ -z $other ]]; then
      die "无法创建发布锁 $lock_name（检查集群连接与权限）"
    fi
    if [[ $force != force ]]; then
      die "另一个发布正在进行：$other
确认它已经停止后，用 --force 接管锁（rollback.sh），或执行 kubectl -n $namespace delete configmap $lock_name"
    fi
    log "接管发布锁（原持有者：$other）"
    k delete configmap "$lock_name" --ignore-not-found >/dev/null
    k create configmap "$lock_name" --from-literal=holder="$holder" >/dev/null
  fi
  lock_held=1
  trap release_lock EXIT
}
release_lock() {
  if [[ -n $lock_held ]]; then
    k delete configmap "$lock_name" --ignore-not-found >/dev/null 2>&1 || true
    lock_held=""
  fi
}

require_installed() {
  local c kind
  for c in "${components[@]}"; do
    kind=$(workload_kind "$c")
    k get "$kind/$c" -o name >/dev/null 2>&1 ||
      die "命名空间 $namespace 中没有 $kind/$c。首次安装请运行 deploy/k8s/deploy.sh"
  done
}

workload_kind() {
  if [[ $1 == server ]] && rollout_exists; then echo rollout; else echo deployment; fi
}

image_of() { k get "$(workload_kind "$1")/$1" -o go-template='{{(index .spec.template.spec.containers 0).image}}'; }

# 运行中的镜像。server 与 worker 不一致时返回空，调用方据此判断为「部分发布」。
current_image() {
  local s w
  s=$(image_of server)
  w=$(image_of worker)
  if [[ $s == "$w" ]]; then
    echo "$s"
  fi
}

# 运行中的配置名与内容，以 server 的 Pod 模板为准。
current_config() { deployed_config server "$(workload_kind server)"; }
config_env() { config_env_of "$(current_config)"; }

# 输出「版本 dirty」，如 "8 0"；还没有迁移表时输出 "0 0"。
schema_state() {
  local out
  out=$(k exec statefulset/mysql -c mysql -- sh -ec \
    'MYSQL_PWD=$MYSQL_PASSWORD mysql -h 127.0.0.1 -u rt -N -B reliable_trade -e "SELECT version, dirty FROM schema_migrations"' \
    2>/dev/null) || out=""
  if [[ -z $out ]]; then
    echo "0 0"
  else
    echo "$out" | awk '{print $1, $2}'
  fi
}

require_schema_clean() {
  local version dirty
  read -r version dirty < <(schema_state)
  if [[ $dirty != 0 ]]; then
    die "数据库迁移版本 $version 处于 dirty 状态（上次迁移中途失败）。按 docs/runbooks/rollback.md「迁移失败」处理后再发布"
  fi
}

# 所有组件的滚动更新都已完成且未暂停。
require_rollouts_settled() {
  local c paused
  for c in "${components[@]}"; do
    if [[ $(workload_kind "$c") == rollout ]]; then
      argo status server --timeout=5s >/dev/null 2>&1 || die "server Rollout 尚未完成，请检查 scripts/canary.sh status"
      continue
    fi
    paused=$(k get deployment "$c" -o go-template='{{if .spec.paused}}true{{end}}')
    if [[ $paused == true ]]; then
      die "deployment/$c 处于暂停状态。确认原因后执行 kubectl -n $namespace rollout resume deployment/$c"
    fi
    if ! k rollout status "deployment/$c" --timeout=5s >/dev/null 2>&1; then
      die "deployment/$c 仍在滚动更新或有未就绪的 Pod。先等待完成；若是失败的发布，请运行 scripts/rollback.sh"
    fi
  done
}

record_names() { k get configmap -l trade-release=record -o go-template='{{range .items}}{{.metadata.name}}{{"\n"}}{{end}}' | sort; }
latest_record() { record_names | tail -n 1; }
record_field() { k get configmap "$1" -o go-template="{{index .data \"$2\"}}"; }

# save_record KIND NOTE：把当前运行状态保存为一条记录，输出记录名。
save_record() {
  local kind=$1 note=${2:-} name image version dirty tmp rev rollout_revision=""
  image=$(current_image)
  [[ -n $image ]] || die "server 与 worker 镜像不一致，不能保存发布记录"
  read -r version dirty < <(schema_state)
  rev=$(git -C "$repo_root" rev-parse --short HEAD 2>/dev/null || echo unknown)
  if rollout_exists; then
    rollout_revision=$(rollout_field '{.metadata.annotations.rollout\.argoproj\.io/revision}')
  fi
  name="trade-release-$(date -u +%Y%m%d-%H%M%S)"
  tmp=$(mktemp)
  config_env >"$tmp"
  k create configmap "$name" \
    --from-literal=kind="$kind" \
    --from-literal=image="$image" \
    --from-literal=schema="$version" \
    --from-literal=config="$(current_config)" \
    --from-literal=created="$(date -u +%FT%TZ)" \
    --from-literal=operator="${USER:-unknown}@$(hostname)" \
    --from-literal=git-rev="$rev" \
    --from-literal=rollout-revision="$rollout_revision" \
    --from-literal=note="$note" \
    --from-file=config.env="$tmp" >/dev/null
  rm -f "$tmp"
  k label configmap "$name" trade-release=record >/dev/null
  # 只保留最近若干条，最旧的先删。
  record_names | head -n "-$records_keep" | while read -r old; do
    k delete configmap "$old" --ignore-not-found >/dev/null
  done
  gc_configs >&2
  echo "$name"
}

# 当前运行状态（镜像 + 配置）是否与某条记录一致。
matches_record() {
  local name=$1 tmp revision
  [[ "$(current_image)" == "$(record_field "$name" image)" ]] || return 1
  if rollout_exists; then
    revision=$(record_field "$name" rollout-revision)
    [[ $revision == "$(rollout_field '{.metadata.annotations.rollout\.argoproj\.io/revision}')" ]] || return 1
  fi
  tmp=$(mktemp)
  record_field "$name" config.env >"$tmp"
  if config_env | diff -q - "$tmp" >/dev/null; then
    rm -f "$tmp"
    return 0
  fi
  rm -f "$tmp"
  return 1
}

print_records() {
  local n
  printf '%-30s %-9s %-7s %-21s %-24s %s\n' RECORD KIND SCHEMA CREATED CONFIG IMAGE
  record_names | while read -r n; do
    printf '%-30s %-9s %-7s %-21s %-24s %s\n' "$n" "$(record_field "$n" kind)" "$(record_field "$n" schema)" \
      "$(record_field "$n" created)" "$(record_field "$n" config)" "$(record_field "$n" image)"
  done
}

# 用指定镜像运行一次对账 Job（只读业务数据，结果写入 reconciliation_runs）。
# 返回 0 = 无 ERROR；2 = 有 ERROR；3 = 对账没能运行（如镜像不可用）。
run_reconcile() {
  local image=$1 job deadline reason failed code
  [[ ${SKIP_RECONCILE:-} == 1 ]] && { log "已按 SKIP_RECONCILE=1 跳过对账"; return 0; }
  job=$(k set image --local -f "$repo_root/deploy/k8s/reconcile.yaml" "*=$image" -o yaml |
    k create -f - -o name)
  log "对账任务 $job（镜像 $image）"
  deadline=$((SECONDS + ${RECONCILE_TIMEOUT:-300}))
  until k wait --for=condition=complete "$job" --timeout=5s >/dev/null 2>&1; do
    failed=$(k get "$job" -o jsonpath='{.status.conditions[?(@.type=="Failed")].status}')
    if [[ $failed == True ]]; then
      k logs "$job" 2>/dev/null | tail -n 40 || true
      code=$(k get pods -l "job-name=${job#job.batch/}" \
        -o jsonpath='{.items[0].status.containerStatuses[0].state.terminated.exitCode}' 2>/dev/null || true)
      if [[ $code == 2 ]]; then
        return 2
      fi
      log "对账任务失败，未得到结果（日志见上）"
      return 3
    fi
    reason=$(k get pods -l "job-name=${job#job.batch/}" \
      -o jsonpath='{.items[0].status.containerStatuses[0].state.waiting.reason}' 2>/dev/null || true)
    if [[ $reason == ErrImagePull || $reason == ImagePullBackOff || $reason == CreateContainerError || $SECONDS -ge $deadline ]]; then
      log "对账任务无法运行（${reason:-超时}）。可用 RECONCILE_IMAGE=<含 /app/reconcile 的镜像> 指定对账镜像"
      k delete "$job" --ignore-not-found >/dev/null
      return 3
    fi
  done
  k logs "$job" | tail -n 40
  return 0
}

# rollout_image IMAGE CONFIG CAUSE：把 Pod 模板切到指定镜像与配置名，然后逐个等待滚动完成。
rollout_image() {
  local image=$1 config=$2 cause=$3 revision=${4:-} c
  for c in "${components[@]}"; do
    if [[ $(workload_kind "$c") == rollout ]]; then
      argo_restore "$image" "$config" "$revision"
    else
      update_deployment "$c" "$image" "$config" "$cause"
    fi
  done
}

update_deployment() {
  local c=$1 image=$2 config=$3 cause=$4 secret patch
  secret=$(k get secret trade-secrets -o jsonpath='{.metadata.resourceVersion}')
  patch=$(config_patch "$c" "$config" "\"metadata\":{\"annotations\":{\"trade-secret-version\":\"$secret\"}}" "$image")
  k patch "deployment/$c" --type strategic -p "$patch" >/dev/null
  k annotate "deployment/$c" --overwrite kubernetes.io/change-cause="$cause" >/dev/null
  k rollout status "deployment/$c" --timeout="${ROLLOUT_TIMEOUT:-300s}"
}

# 网关路由（ADR 0005、0006）：同一条根路由在原生权重和租户路由间切换。
route_name=server
route_exists() { k get httproute "$route_name" -o name >/dev/null 2>&1; }

route_load() {
  local snapshot count stable_name canary_name router_name router_weight extra
  snapshot=$(k get httproute "$route_name" -o go-template='{{.metadata.resourceVersion}} {{.metadata.generation}} {{with .metadata.annotations}}yes {{or (index . "reliable-trade/canary-stop") "-"}}{{else}}no -{{end}} {{len .spec.rules}}{{range (index .spec.rules 0).backendRefs}} {{.name}} {{.weight}}{{end}}') || return
  read -r route_revision route_generation route_annotations route_stop_token count stable_name route_stable canary_name route_canary router_name router_weight extra <<< "$snapshot"
  [[ $count == 1 && $stable_name == server-stable && $canary_name == server-canary && -z $extra ]] &&
    [[ -z $router_name || ( $router_name == tenant-router && $router_weight == 100 ) ]] ||
    die "HTTPRoute $route_name 应有一条规则，后端顺序为 [server-stable, server-canary, 可选 tenant-router]"
  route_tenant=$router_name
}

route_refresh() {
  # 控制器可更新 status；只有路由规则变化或新的中止请求会使原操作失效。
  local generation=$route_generation stop_token=$route_stop_token
  route_load && [[ $route_generation == "$generation" && $route_stop_token == "$stop_token" ]]
}

route_patch_backends() {
  local refs=$1 fence=${2:-} annotation_patch="" result
  # 中止即使遇到已归零的路由也要变更版本，使并发的启用操作无法提交旧快照。
  if [[ -n $fence ]]; then
    if [[ $route_annotations == yes ]]; then
      annotation_patch=",{\"op\":\"add\",\"path\":\"/metadata/annotations/reliable-trade~1canary-stop\",\"value\":\"$fence\"}"
    else
      annotation_patch=",{\"op\":\"add\",\"path\":\"/metadata/annotations\",\"value\":{\"reliable-trade/canary-stop\":\"$fence\"}}"
    fi
  fi
  result=$(k patch httproute "$route_name" --type json -o jsonpath='{.metadata.resourceVersion}{" "}{.metadata.generation}' -p "[
    {\"op\":\"test\",\"path\":\"/metadata/resourceVersion\",\"value\":\"$route_revision\"},
    {\"op\":\"replace\",\"path\":\"/spec/rules/0/backendRefs\",\"value\":$refs}$annotation_patch]") || return
  read -r route_revision route_generation <<< "$result"
}

route_set_canary_weight() {
  local n=$1
  route_patch_backends "[{\"name\":\"server-stable\",\"port\":8080,\"weight\":$((100 - n))},{\"name\":\"server-canary\",\"port\":8080,\"weight\":$n}]" "${2:-}" || return
  log "权重 stable=$((100 - n)) canary=$n"
}

route_set_tenant() {
  route_patch_backends '[{"name":"server-stable","port":8080,"weight":0},{"name":"server-canary","port":8080,"weight":0},{"name":"tenant-router","port":8080,"weight":100}]'
}

route_stop_canary() {
  local attempt fence
  fence="$(date -u +%s)-$$-$RANDOM"
  for attempt in 1 2 3; do
    if route_load && route_set_canary_weight 0 "$fence"; then
      return 0
    fi
  done
  die "未能将流量切回 stable，检查 HTTPRoute $route_name 后重试"
}

route_wait_accepted() {
  local deadline=$((SECONDS + 45)) accepted
  until ((SECONDS >= deadline)); do
    accepted=$(k --request-timeout=5s get httproute "$route_name" -o go-template='{{$generation := .metadata.generation}}{{range .status.parents}}{{if eq .parentRef.name "trade-gateway"}}{{range .conditions}}{{if and (eq .type "Accepted") (eq .status "True") (eq .observedGeneration $generation)}}true{{end}}{{end}}{{end}}{{end}}') || accepted=""
    if [[ $accepted == true ]]; then
      return 0
    fi
    sleep 1
  done
  die "网关尚未确认最新 HTTPRoute $route_name，保留 canary 副本"
}

# shellcheck source=scripts/lib/rollouts.sh
source "$repo_root/scripts/lib/rollouts.sh"
