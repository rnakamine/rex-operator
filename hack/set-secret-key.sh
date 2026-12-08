#!/usr/bin/env bash
# Set one key of a Secret from a pasted value, without echoing it or putting it
# on a command line. Creates the Secret if it does not exist; other keys are kept.
# Usage: hack/set-secret-key.sh SECRET KEY [NAMESPACE]
#   e.g. hack/set-secret-key.sh agent-credentials CLAUDE_CODE_OAUTH_TOKEN
set -euo pipefail
[ $# -ge 2 ] || { echo "usage: $0 SECRET KEY [NAMESPACE]" >&2; exit 2; }
name="$1" key="$2" ns="${3:-default}"
read -rsp "Value for ${key}: " value
echo
[ -n "$value" ] || { echo "empty value" >&2; exit 1; }

patch="$(mktemp)"
trap 'rm -f "$patch"' EXIT
chmod 600 "$patch"
jq -n --arg k "$key" --arg v "$value" '{stringData: {($k): $v}}' > "$patch"
if ! kubectl get secret "$name" -n "$ns" >/dev/null 2>&1; then
  kubectl create secret generic "$name" -n "$ns" >/dev/null
fi
kubectl patch secret "$name" -n "$ns" --type merge --patch-file "$patch" >/dev/null
echo "set ${key} in secret ${ns}/${name}"
