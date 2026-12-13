# shellcheck shell=bash
# Argo owns the public route weights and the stable/canary Service selectors.

argo() { kubectl argo rollouts "$@" --context "$context" --namespace "$namespace"; }

rollout_field() { k get rollout/server -o "jsonpath=$1"; }

rollout_wait() { argo status server --timeout="${ROLLOUT_TIMEOUT:-300s}"; }

rollout_analysis_manifest() {
  sed "s/prometheus\.reliable-trade\.svc/prometheus.$namespace.svc/" \
    "$repo_root/deploy/k8s/rollouts/analysis.yaml" | k apply -f -
}

rollout_enable() {
  local manifests="$repo_root/deploy/k8s" image config secret refs
  argo version >/dev/null
  k get service prometheus -o name >/dev/null || die "请先部署 Prometheus"
  acquire_lock
  k apply -f "$manifests/rollouts/gateway-role.yaml"
  rollout_analysis_manifest
  if ! rollout_exists; then
    require_installed
    require_rollouts_settled
    require_schema_clean
    image=$(current_image)
    [[ -n $image ]] || die "server 与 worker 镜像不一致"
    config=$(current_config)
    refs=$(k get httproute/server -o go-template='{{len .spec.rules}}{{range (index .spec.rules 0).backendRefs}} {{.name}} {{.weight}}{{end}}')
    case $refs in
      '1 server-stable 100 server-canary 0')
        k patch httproute/server --type=json -p '[
          {"op":"test","path":"/spec/rules/0/backendRefs/0/name","value":"server-stable"},
          {"op":"test","path":"/spec/rules/0/backendRefs/1/weight","value":0},
          {"op":"replace","path":"/spec/rules/0/backendRefs/0/name","value":"server"}]'
        ;;
      '1 server 100 server-canary 0') ;;
      *) die "请先中止现有手动灰度，使 HTTPRoute 恢复 stable 100%" ;;
    esac
    rollout_stop_preview
    k patch service/server-canary --type=merge -p '{"spec":{"selector":{"app":"trade-server"}}}'
    secret=$(k get secret trade-secrets -o jsonpath='{.metadata.resourceVersion}')
    k set image --local -f "$manifests/server.yaml" "server=$image" -o yaml |
      k patch --local -f - -o yaml -p "$(config_patch server "$config" "\"metadata\":{\"annotations\":{\"trade-secret-version\":\"$secret\"}}")" |
      k patch --local -f - --type=json --patch-file "$manifests/rollouts/server.patch.json" -o yaml | k apply -f -
  fi
  rollout_wait
  route_wait_accepted
  k patch service/server-stable --type=merge -p '{"spec":{"selector":{"track":"stable"}}}'
  if [[ -n $(k get deployment/server --ignore-not-found -o name) ]]; then
    k scale deployment/server --replicas=0
  fi
  log "Argo Rollouts 已接管 server；worker 继续由 Deployment 管理"
}

rollout_require_preview() {
  local step reason ready
  step=$(rollout_field '{.status.currentStepIndex}')
  reason=$(rollout_field '{.status.pauseConditions[*].reason}')
  [[ $step == 1 && $reason == CanaryPauseStep ]] || die "当前不在内部验证步骤，查看 scripts/canary.sh status"
  ready=$(k get endpointslices -l kubernetes.io/service-name=server-canary -o go-template='{{range .items}}{{range .endpoints}}{{if .conditions.ready}}ready{{end}}{{end}}{{end}}')
  [[ -n $ready ]] || die "canary 暂无就绪端点，查看 scripts/canary.sh status"
}

rollout_stop_preview() {
  local preview
  preview=$(k get deployment/tenant-router --ignore-not-found -o name)
  if [[ -n $preview ]]; then
    k scale deployment/tenant-router --replicas=0 >/dev/null
    k rollout status deployment/tenant-router --timeout="${ROLLOUT_TIMEOUT:-300s}" >/dev/null
  fi
}

rollout_abort() {
  local current stable observed generation aborted weight deadline=$((SECONDS + 60))
  current=$(rollout_field '{.status.currentPodHash}')
  stable=$(rollout_field '{.status.stableRS}')
  observed=$(rollout_field '{.status.observedGeneration}')
  generation=$(rollout_field '{.metadata.generation}')
  aborted=$(rollout_field '{.status.abort}')
  if [[ $observed != "$generation" || ( $current != "$stable" && $aborted != true ) ]]; then
    argo abort server
  fi
  until ((SECONDS >= deadline)); do
    weight=$(k get httproute/server -o 'jsonpath={.spec.rules[0].backendRefs[?(@.name=="server-canary")].weight}')
    if [[ $weight == 0 ]]; then
      route_wait_accepted
      rollout_stop_preview
      return 0
    fi
    sleep 1
  done
  die "等待 Argo 将公开路由切回 stable 超时"
}

argo_restore() {
  local image=$1 config=$2 recorded=$3 revision secret generation observed deadline stable
  stable=$(rollout_field '{.status.stableRS}')
  revision=$(k get replicasets -l app=trade-server -o go-template='{{range .items}}{{$rs := .}}{{range .metadata.ownerReferences}}{{if and (eq .kind "Rollout") (eq .name "server")}}{{index $rs.metadata.annotations "rollout.argoproj.io/revision"}} {{(index $rs.spec.template.spec.containers 0).image}} {{range (index $rs.spec.template.spec.containers 0).envFrom}}{{with .configMapRef}}{{.name}}{{end}}{{end}} {{index $rs.metadata.labels "rollouts-pod-template-hash"}}{{"\n"}}{{end}}{{end}}{{end}}' |
    awk -v image="$image" -v config="$config" -v recorded="$recorded" -v stable="$stable" '
      $1 ~ /^[0-9]+$/ && $2 == image && $3 == config {
        if ($1 == recorded) { print $1; matched = 1; exit }
        if ($4 == stable) fallback = $1
      }
      END { if (!matched && fallback) print fallback }')
  if [[ -n $revision ]]; then
    argo undo server --to-revision "$revision"
  else
    secret=$(k get secret trade-secrets -o jsonpath='{.metadata.resourceVersion}')
    k patch rollout/server --type=json -p "[
      {\"op\":\"test\",\"path\":\"/spec/template/spec/containers/0/name\",\"value\":\"server\"},
      {\"op\":\"replace\",\"path\":\"/spec/template/spec/containers/0/image\",\"value\":\"$image\"},
      {\"op\":\"replace\",\"path\":\"/spec/template/spec/containers/0/envFrom/0/configMapRef/name\",\"value\":\"$config\"},
      {\"op\":\"add\",\"path\":\"/spec/template/metadata/annotations/trade-secret-version\",\"value\":\"$secret\"}]"
  fi
  # Only this explicit rollback path may skip canary analysis for the selected previous image.
  generation=$(rollout_field '{.metadata.generation}')
  deadline=$((SECONDS + 60))
  while :; do
    observed=$(rollout_field '{.status.observedGeneration}')
    [[ $observed == "$generation" ]] && break
    ((SECONDS < deadline)) || die "Argo 未观测到回滚模板，保留当前 stable 流量"
    sleep 1
  done
  argo promote server --full
  rollout_wait
}

configure_tenant_router() {
  local mode=$1 value=$2 image=$3 stable_addr=$4 secret dir="$repo_root/deploy/k8s/gateway"
  secret=$(k get secret trade-secrets -o jsonpath='{.metadata.resourceVersion}')
  k apply -f "$dir/tenant-router-service.yaml"
  k set image --local -f "$dir/tenant-router.yaml" "tenant-router=$image" -o yaml |
    k set env --local -f - "RT_TENANT_ROUTING_MODE=$mode" "RT_TENANT_ROUTING_VALUE=$value" "RT_TENANT_STABLE_ADDR=$stable_addr" -o yaml |
    k patch --local -f - --type merge -o yaml -p "{\"spec\":{\"template\":{\"metadata\":{\"annotations\":{\"trade-secret-version\":\"$secret\"}}}}}" |
    k apply -f -
  k rollout status deployment/tenant-router --timeout="${ROLLOUT_TIMEOUT:-300s}"
}
