#!/usr/bin/env bash
slots> [image]|slots> [image]: installs the webhook pointed at the EBS driver.
set -euo pipefail
MODE=$1; W=$(cd "$(dirname "$0")/.." && pwd)
IMAGE=${2:?usage: install.sh <spread|slots> <image>}
kubectl apply -f "$W/deploy/namespace.yaml" -f "$W/deploy/rbac.yaml"
kubectl create configmap csi-volume-slots-webhook -n csi-volume-slots --dry-run=client -o yaml \
  --from-literal=config.yaml="$(printf 'mode: %s\ndriverName: ebs.csi.aws.com\ndefaultLimit: 4\nnodePoolLimits: {burst: 4}\n' "$MODE")" | kubectl apply -f -
kubectl apply -f "$W/deploy/webhook.yaml"
sed "s|ko://csi-volume-slots-webhook/cmd/webhook|$IMAGE|" "$W/deploy/deployment.yaml" | kubectl apply -f -
kubectl rollout restart deploy/csi-volume-slots-webhook -n csi-volume-slots
kubectl rollout status deploy/csi-volume-slots-webhook -n csi-volume-slots --timeout=180s
echo "caBundle bytes: $(kubectl get mutatingwebhookconfiguration csi-volume-slots-webhook -o jsonpath='{.webhooks[0].clientConfig.caBundle}' | base64 -d | wc -c)"
kubectl logs -n csi-volume-slots deploy/csi-volume-slots-webhook | grep -E 'config|caBundle|serving'
