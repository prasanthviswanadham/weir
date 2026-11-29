#!/usr/bin/env bash
# Fails when any Role/ClusterRole rendered by the chart grants a verb other
# than get, list or watch. Weir must stay read-only on the cluster.
set -euo pipefail
chart="${1:-deploy/helm/weir}"
rendered=$(helm template weir "$chart" --set rbac.grafanaOperator=true --set rbac.sloCRDs=true \
  && helm template weir "$chart" --set rbac.scope=namespaced --set 'rbac.namespaces={a,b}')
bad=$(printf '%s\n' "$rendered" | awk '/^kind: (Cluster)?Role$/{inrole=1} /^---/{inrole=0} inrole && /verbs:/{print}' \
  | grep -Eo '"[a-z]+"' | tr -d '"' | grep -Ev '^(get|list|watch)$' || true)
if [ -n "$bad" ]; then
  echo "chart grants write verbs: $bad" >&2
  exit 1
fi
if printf '%s\n' "$rendered" | grep -q 'resources: \[.*"secrets"'; then
  echo "chart grants access to secrets" >&2
  exit 1
fi
echo "chart RBAC is read-only"
