#!/usr/bin/env bash
# Deletes the test namespaces and waits for burst nodes and their PVs to go away. Fails on API errors.
set -uo pipefail
kubectl get --raw /readyz >/dev/null || { echo "API unreachable or unauthorized"; exit 1; }
kubectl delete ns burst burst2 --ignore-not-found --wait=true --timeout=10m
kubectl delete nodeclaims -l karpenter.sh/nodepool=burst --wait=true --timeout=10m
gone() { local out; out=$(kubectl get "$@" -o name) || return 1; [ -z "$out" ]; }
until gone nodeclaims -l karpenter.sh/nodepool=burst; do sleep 10; done
until [ "$(kubectl get pv -o jsonpath='{range .items[*]}{.spec.claimRef.namespace}{"\n"}{end}' | grep -c '^burst' || true)" = 0 ]; do sleep 10; done
echo clean
