#!/usr/bin/env bash
# run.sh <name> <scenario>
#   one-pv-50  50 one-PV pods (StatefulSet) in ns burst
#   shared     Deployment of 20 replicas on ONE PVC + 30 one-PV pods, ns burst
#   xns        25 one-PV pods in each of ns burst and burst2
# Pods: 250m/512Mi, 1Gi gp3 WFFC PVCs, NodePool burst.
set -euo pipefail
NAME=$1 SCEN=$2; W=$(cd "$(dirname "$0")/.." && pwd)
OUT=$W/results/$NAME; rm -rf "$OUT"; mkdir -p "$OUT"
sts() { # ns name replicas
cat <<Y
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: $2, namespace: $1}
spec:
  replicas: $3
  podManagementPolicy: Parallel
  serviceName: $2
  selector: {matchLabels: {burst: "true", app: $2}}
  template:
    metadata: {labels: {burst: "true", app: $2}}
    spec:
      nodeSelector: {karpenter.sh/nodepool: burst}
      tolerations: [{key: burst, operator: Exists, effect: NoSchedule}]
      terminationGracePeriodSeconds: 1
      containers:
      - name: c
        image: public.ecr.aws/docker/library/busybox:1.37
        command: [sleep, "86400"]
        resources: {requests: {cpu: 250m, memory: 512Mi}}
        volumeMounts: [{name: d, mountPath: /data}]
  volumeClaimTemplates:
  - metadata: {name: d}
    spec: {accessModes: [ReadWriteOnce], storageClassName: gp3-wffc, resources: {requests: {storage: 1Gi}}}
---
Y
}
shared() { # ns replicas; EBS is RWO, so the harness pins the sharers to one node with pod affinity
cat <<Y
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: shared, namespace: $1}
spec: {accessModes: [ReadWriteOnce], storageClassName: gp3-wffc, resources: {requests: {storage: 1Gi}}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: sharer, namespace: $1}
spec:
  replicas: $2
  selector: {matchLabels: {burst: "true", app: sharer}}
  template:
    metadata: {labels: {burst: "true", app: sharer}}
    spec:
      nodeSelector: {karpenter.sh/nodepool: burst}
      tolerations: [{key: burst, operator: Exists, effect: NoSchedule}]
      terminationGracePeriodSeconds: 1
      affinity:
        # Attempt 1 stalled: kube-scheduler bound the first sharer to a small node planned for
        # one-PV pods, and the affinity pinned all 20 there. Require a node that fits all 20.
        nodeAffinity:
          requiredDuringSchedulingIgnoredDuringExecution:
            nodeSelectorTerms: [{matchExpressions: [{key: karpenter.k8s.aws/instance-cpu, operator: In, values: ["8"]}]}]
        podAffinity:
          requiredDuringSchedulingIgnoredDuringExecution:
          - {topologyKey: kubernetes.io/hostname, labelSelector: {matchLabels: {app: sharer}}}
      containers:
      - name: c
        image: public.ecr.aws/docker/library/busybox:1.37
        command: [sleep, "86400"]
        resources: {requests: {cpu: 250m, memory: 512Mi}}
        volumeMounts: [{name: d, mountPath: /data}]
      volumes: [{name: d, persistentVolumeClaim: {claimName: shared}}]
---
Y
}
NSS="burst"
case $SCEN in
  one-pv-50) N=50; sts burst w 50 > "$OUT/workload.yaml";;
  shared) N=50; { shared burst 20; sts burst w 30; } > "$OUT/workload.yaml";;
  xns) N=50; NSS="burst burst2"; { sts burst w 25; sts burst2 w 25; } > "$OUT/workload.yaml";;
  *) echo "unknown scenario $SCEN"; exit 1;;
esac
for ns in $NSS; do kubectl create ns $ns --dry-run=client -o yaml | kubectl apply -f - >/dev/null; done
WH=$(kubectl get mutatingwebhookconfiguration csi-volume-slots-webhook -o name 2>/dev/null || true)
MODE=off; [ -n "$WH" ] && MODE=$(kubectl get cm -n csi-volume-slots csi-volume-slots-webhook -o jsonpath='{.data.config\.yaml}' | awk '/^mode:/{print $2}')
echo "$MODE" > "$OUT/webhook-mode"
kubectl get deploy -n kube-system karpenter -o jsonpath='{.spec.template.spec.containers[0].image}{"\n"}' > "$OUT/karpenter-image"
START=$(date +%s); date -u +%FT%TZ > "$OUT/start"
kubectl apply -f "$OUT/workload.yaml" >/dev/null
echo "t_s,running,nodeclaims,nodes_ready" > "$OUT/timeline.csv"
while :; do
  T=$(( $(date +%s) - START ))
  R=$(kubectl get pods -A -l burst=true --field-selector=status.phase=Running --no-headers 2>/dev/null | wc -l)
  C=$(kubectl get nodeclaims -l karpenter.sh/nodepool=burst --no-headers 2>/dev/null | wc -l)
  NR=$(kubectl get nodes -l karpenter.sh/nodepool=burst --no-headers 2>/dev/null | grep -c ' Ready' || true)
  echo "$T,$R,$C,$NR" >> "$OUT/timeline.csv"
  [ "$R" -ge "$N" ] && break
  [ "$T" -ge 900 ] && echo TIMEOUT >> "$OUT/timeline.csv" && break
  sleep 5
done
sleep 20  # let VolumeAttachments settle before counting
kubectl get nodeclaims -l karpenter.sh/nodepool=burst -o custom-columns=NAME:.metadata.name,TYPE:.metadata.labels.node\\.kubernetes\\.io/instance-type,CREATED:.metadata.creationTimestamp --no-headers | sort -k3 > "$OUT/nodeclaims.txt"
for n in $(kubectl get nodes -l karpenter.sh/nodepool=burst -o name); do kubectl get csinode ${n#node/} -o jsonpath='{.metadata.name}{" "}{.spec.drivers[?(@.name=="ebs.csi.aws.com")].allocatable.count}{"\n"}'; done > "$OUT/csinode-limits.txt"
kubectl get pods -A -l burst=true -o json > "$OUT/pods.json"
# distinct PVCs per node from pod -> PVC -> node, and attached VolumeAttachments per node
jq -r '.items[] | select(.spec.nodeName) | .metadata.namespace as $ns | .spec.nodeName as $n | .spec.volumes[] | select(.persistentVolumeClaim) | "\($n) \($ns)/\(.persistentVolumeClaim.claimName)"' "$OUT/pods.json" | sort -u | awk '{print $1}' | sort | uniq -c | awk '{print $2, $1}' > "$OUT/pvcs-per-node.txt"
jq -r '.items[] | select(.spec.nodeName) | .spec.nodeName' "$OUT/pods.json" | sort | uniq -c | awk '{print $2, $1}' > "$OUT/pods-per-node.txt"
BURSTNODES=$(kubectl get nodes -l karpenter.sh/nodepool=burst -o jsonpath='{.items[*].metadata.name}')
kubectl get volumeattachments -o json | jq -r --arg nodes "$BURSTNODES" '($nodes|split(" ")) as $b | .items[] | select(.status.attached==true and (.spec.nodeName as $n | $b | index($n))) | .spec.nodeName' | sort | uniq -c | awk '{print $2, $1}' > "$OUT/attached-per-node.txt"
jq -r '.items[] | select(.spec.nodeName) | "\(.spec.nodeName) \(.metadata.namespace)/\(.metadata.name) \(.metadata.annotations["csi.volume-slots/mutated"] // "-")"' "$OUT/pods.json" | sort > "$OUT/pod-placement.txt"
MUT=$(jq '[.items[] | select(.metadata.annotations["csi.volume-slots/mutated"])] | length' "$OUT/pods.json")
SHAREDNODES=$(jq -r '[.items[] | select(.metadata.labels.app=="sharer") | .spec.nodeName] | unique | length' "$OUT/pods.json")
for ns in $NSS; do kubectl get events -n $ns --sort-by=.lastTimestamp; done > "$OUT/events.txt" 2>&1 || true
FS=$(grep -c FailedScheduling "$OUT/events.txt" || true); FA=$(grep -cE 'FailedAttach|AttachVolume.Attach failed' "$OUT/events.txt" || true)
B=$(awk '{print $3}' "$OUT/nodeclaims.txt" | sort -u | wc -l)
MAXPVC=$(awk '{print $2}' "$OUT/pvcs-per-node.txt" | sort -n | tail -1); MAXVA=$(awk '{print $2}' "$OUT/attached-per-node.txt" | sort -n | tail -1)
echo "name=$NAME scenario=$SCEN webhook=$MODE pods=$N all_running_s=$T nodeclaims=$(wc -l < "$OUT/nodeclaims.txt") launch_batches=$B max_pvcs_per_node=${MAXPVC:-0} max_attached_per_node=${MAXVA:-0} mutated_pods=$MUT sharer_nodes=$SHAREDNODES failed_scheduling_events=$FS failed_attach_events=$FA" | tee "$OUT/summary.txt"
