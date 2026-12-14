# shellcheck shell=bash
# 版本化 trade-config 的公共函数。deploy/k8s/deploy.sh 与 scripts/lib/release.sh 会 source 本文件，调用方需先定义 k()。
#
# 每份配置保存为不可变 ConfigMap trade-config-<hash>（标签 trade-config=versioned），hash 是排序后
# KEY=VALUE 行的 SHA-256 前 10 位，内容相同即名称相同。server、worker 与迁移 Job 的 Pod 模板用 envFrom
# 引用具体名称，因此：
# - 改配置等于改 Pod 模板，自动触发滚动更新；
# - 旧 ReplicaSet 始终引用旧名称，发布失败时旧 Pod 重启仍加载旧配置；
# - 回滚只需把模板切回旧名称，不改写任何 ConfigMap。
# 配置值必须是单行文本（它们本来就作为环境变量注入）。

config_base=trade-config
configs_keep=${CONFIGS_KEEP:-5}
config_env_template='{{range $k, $v := .data}}{{$k}}={{$v}}{{"\n"}}{{end}}'

# 输出 ConfigMap 清单文件中 data 的 KEY=VALUE 行（按键排序）。
config_env_of_file() { k create --dry-run=client -f "$1" -o go-template="$config_env_template"; }
# 输出集群中某个 ConfigMap 的 KEY=VALUE 行（按键排序）。
config_env_of() { k get configmap "$1" -o go-template="$config_env_template"; }
# 由 KEY=VALUE 行（标准输入）得到配置名。
config_name_of_env() { printf '%s-%s\n' "$config_base" "$(sha256sum | cut -c1-10)"; }

# ensure_config ENV_FILE：确保与该内容对应的不可变 ConfigMap 存在，输出其名称。已存在时不做改动。
ensure_config() {
  local env_file=$1 name
  name=$(config_name_of_env <"$env_file")
  if ! k get configmap "$name" -o name >/dev/null 2>&1; then
    k create configmap "$name" --from-env-file="$env_file" --dry-run=client -o yaml |
      k patch --local -f - --type merge -o yaml \
        -p '{"immutable":true,"metadata":{"labels":{"trade-config":"versioned"}}}' |
      k create -f - >/dev/null 2>&1 ||
      k get configmap "$name" -o name >/dev/null || return 1
  fi
  # 防止 --from-env-file 改写了某个值（例如带引号或空白），导致名称与内容不符。
  if [[ "$(config_env_of "$name" | config_name_of_env)" != "$name" ]]; then
    printf '错误：%s 的内容与名称不一致，检查配置值是否含特殊字符\n' "$name" >&2
    return 1
  fi
  echo "$name"
}

# 某个应用 Pod 模板引用的配置名。
deployed_config() {
  k get "${2:-deployment}/$1" -o go-template='{{range .spec.template.spec.containers}}{{range .envFrom}}{{with .configMapRef}}{{.name}}{{"\n"}}{{end}}{{end}}{{end}}' |
    head -n 1
}

rollout_exists() { k get rollout/server -o name >/dev/null 2>&1; }

# config_patch CONTAINER NAME [EXTRA [IMAGE]]：在同一个 Pod 模板补丁里更新配置和可选的镜像。
config_patch() {
  local container=$1 name=$2 extra=${3:-} image=${4:-} image_field=""
  if [[ -n $image ]]; then
    printf -v image_field '"image":"%s",' "$image"
  fi
  printf '{"spec":{"template":{%s"spec":{"containers":[{"name":"%s",%s"envFrom":[{"configMapRef":{"name":"%s"}}]}]}}}}' \
    "${extra:+$extra,}" "$container" "$image_field" "$name"
}

# 回收配置：保留 Deployment、ReplicaSet（含 rollout undo 可回到的旧版本）、未结束的 Job 和发布记录引用的配置，
# 以及最新的 CONFIGS_KEEP 份；其余删除。#11 之前的共享 trade-config 在无人引用后一并删除。
gc_configs() {
  local refs name i=0
  local refs_tpl='{{range .spec.template.spec.containers}}{{range .envFrom}}{{with .configMapRef}}{{.name}}{{"\n"}}{{end}}{{end}}{{end}}'
  refs=$(
    {
      k get deployments,replicasets -o go-template="{{range .items}}$refs_tpl{{end}}"
      if rollout_exists; then
        k get rollout/server -o go-template="$refs_tpl"
      fi
      k get jobs -o go-template="{{range .items}}{{if .status.active}}$refs_tpl{{end}}{{end}}"
      k get configmap -l trade-release=record -o go-template='{{range .items}}{{with .data.config}}{{.}}{{"\n"}}{{end}}{{end}}'
    } | sort -u
  ) || return 0
  while read -r name; do
    i=$((i + 1))
    if ((i > configs_keep)) && ! grep -qxF "$name" <<<"$refs"; then
      k delete configmap "$name" --ignore-not-found >/dev/null && echo "已回收配置 $name"
    fi
  done < <(k get configmap -l trade-config=versioned --sort-by=.metadata.creationTimestamp \
    -o go-template='{{range .items}}{{.metadata.name}}{{"\n"}}{{end}}' | tac)
  if k get configmap "$config_base" -o name >/dev/null 2>&1 && ! grep -qxF "$config_base" <<<"$refs"; then
    k delete configmap "$config_base" --ignore-not-found >/dev/null && echo "已删除不再引用的旧共享配置 $config_base"
  fi
  return 0
}
