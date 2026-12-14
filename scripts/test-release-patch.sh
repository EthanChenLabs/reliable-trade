#!/usr/bin/env bash
set -euo pipefail

KUBE_CONTEXT=release-test
# shellcheck source=scripts/lib/release.sh
source "$(dirname "$0")/lib/release.sh"

deployment_patch=""
k() {
  case $1 in
    get) printf '42' ;;
    patch) deployment_patch=${@: -1} ;;
    annotate|rollout) ;;
    *) return 1 ;;
  esac
}

update_deployment worker reliable-trade:target trade-config-target 'promote reliable-trade:target'
"${RELEASE_TEST_PYTHON:-python3}" - "$deployment_patch" <<'PY'
import json
import sys

template = json.loads(sys.argv[1])["spec"]["template"]
assert template["metadata"]["annotations"]["trade-secret-version"] == "42"
assert template["spec"]["containers"] == [
    {
        "name": "worker",
        "image": "reliable-trade:target",
        "envFrom": [{"configMapRef": {"name": "trade-config-target"}}],
    }
], template
PY
