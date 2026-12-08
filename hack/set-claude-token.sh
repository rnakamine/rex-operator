#!/usr/bin/env bash
# Store a Claude Code OAuth token (from `claude setup-token`) in a Secret
# without echoing it or leaving it in shell history.
# Usage: hack/set-claude-token.sh [secret-name] [namespace]
set -euo pipefail
name="${1:-claude-code}"
ns="${2:-default}"
read -rsp "Paste the token from 'claude setup-token': " token
echo
[ -n "$token" ] || { echo "empty token" >&2; exit 1; }
kubectl create secret generic "$name" -n "$ns" --from-literal=token="$token" \
  --dry-run=client -o yaml | kubectl apply -f -
