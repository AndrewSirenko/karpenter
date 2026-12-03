# csi-volume-slots-webhook

Prototype mutating admission webhook that lets Karpenter plan a CSI driver's per-node volume limit in one pass, with no Karpenter change. Written with an AI coding agent.

## Problem

Some CSI drivers report a per-node volume limit that comes from driver configuration, not from the instance type. Examples are EBS with `volumeAttachLimit` and EFS with `volumeAttachLimitOptIn`. The limit appears on the node's CSINode only after the node registers. Until then, Karpenter treats the driver's volumes as unlimited and packs a whole burst onto each planned node. kube-scheduler then binds only up to the limit, the rest go back to pending, and Karpenter launches again, one round at a time.

The webhook turns the limit into pod scheduling constraints that Karpenter and kube-scheduler already understand.

## How it works

On every pod CREATE outside `kube-system` and its own namespace:

1. Find the pod's limit (see Config). If it is 0, skip.
2. Resolve each `persistentVolumeClaim` volume as PVC -> PV -> `spec.csi.driver`. An unbound PVC falls back to its StorageClass `provisioner`. A missing PVC is logged and skipped. Generic ephemeral volumes are skipped, because the PVC name isn't known at admission. If no volume belongs to the driver, skip.
3. Volume identity is the PV name. For an unbound PVC it is `pvc-<PVC UID>`, the name external-provisioner gives the PV it creates, so the identity holds after binding.
4. Mutate the pod according to the mode, then add `csi.volume-slots/mutated` describing the change.

Every error admits the pod unchanged: `failurePolicy: Ignore` on the webhook, and the handler returns `allowed` on every internal error. Pods with more distinct volumes than the limit are left alone, because they can never schedule.

### Mode `spread` (simple)

- Label `csi.volume-slots/has-volume=true`.
- Add a `kubernetes.io/hostname` topology spread with `whenUnsatisfiable: DoNotSchedule` and `maxSkew = floor(limit / k)`, where k is the number of distinct driver volumes in the pod.

Karpenter assumes the hostname global minimum is 0 for a new node, so `maxSkew` works as a per-node pod cap.

Holes:
- **Namespace-scoped.** Spread constraints count only pods in the incoming pod's namespace, in both Karpenter and kube-scheduler. Two namespaces can each put `limit` pods on one planned node.
- **Counts pods, not volumes.** Pods that share a PV each take a place. Pods with different k share one label but have different `maxSkew` values, so a node can still exceed the limit when they mix.

### Mode `slots` (counts volumes)

- Each distinct volume gets a slot `c` in `0..L-1`, where L is the limit. It's persisted as annotation `csi.volume-slots/slot` on the PV, or on the PVC while it's unbound. A volume with no slot gets the least-used slot, with ties broken round-robin. The k volumes of one pod always get k different slots.
- The pod gets label `csi.volume-slots/<c>=<volume>` per volume. A volume name that isn't a valid label value is replaced by `h` + 40 hex characters of its SHA-256.
- The pod gets one required pod anti-affinity term per slot:

```yaml
- topologyKey: kubernetes.io/hostname
  namespaceSelector: {}            # every namespace
  labelSelector:
    matchExpressions:
    - {key: csi.volume-slots/0, operator: Exists}
    - {key: csi.volume-slots/0, operator: NotIn, values: [<this pod's volume in slot 0>]}
```

Each node can hold only one volume per slot, so at most L distinct volumes across all namespaces. Pods that share a volume carry the same label value and don't repel each other, so they can still share a node.

Slot persistence and races:
- **First writer wins.** The slot write is a merge patch that carries `metadata.resourceVersion`, so a concurrent write gets a 409 Conflict. The loser re-reads the object and adopts the stored slot.
- **One replica is serialized.** A mutex orders assignment within one replica, so a burst of new volumes is balanced across slots.
- **Usage counts are rebuilt** from the cluster at startup and every 2 minutes (`--resync`).
- **Dry-run requests** (`sideEffects: NoneOnDryRun`) return the patch without writing a slot.
- **Remaining race:** two replicas can first see the same volume at the same moment. The resourceVersion precondition makes them agree on one slot. If that would give one pod two volumes in the same slot, the pod is admitted unchanged. The prototype runs one replica.

Trade-offs:
- **Slot fragmentation.** A node holds one volume per slot, not any L volumes. kube-scheduler can bind a pod to a different node than the one Karpenter planned, which can leave nodes underfilled and add a node.
- **Anti-affinity cost.** Every distinct volume is a distinct label selector, so it becomes its own topology group in Karpenter. Karpenter lists pods once per group per selected namespace, and checks every pod against every inverse anti-affinity group. kube-scheduler's InterPodAffinity plugin also pays more with required anti-affinity across all namespaces. There was no visible cost at 50 distinct volumes; it hasn't been measured at thousands.
- **Mixed limits.** Slots are absolute indexes in `0..max(limit)-1`, and a pod uses `c mod L` for its own limit L. A pod that doesn't pin a NodePool gets the smallest limit, and its slots don't line up with a NodePool that has a larger limit. Pin pods to NodePools when limits differ.
- **Labels reflect creation.** Pods carry volume names in labels, as of when the pod was created.

## Karpenter internals it relies on

Checked against kubernetes-sigs/karpenter `150cb10e`.

| Behavior | Where |
|---|---|
| Hostname spread on a new NodeClaim assumes the global minimum is 0, so `count <= maxSkew` caps pods per node | `pkg/controllers/provisioning/scheduling/topologygroup.go:237-251`, `domainMinCount` at `:298-302` |
| Spread groups count only the pod's own namespace (`sets.New(p.Namespace)`) | `topology.go:480-484` |
| Only `DoNotSchedule` is hard. `ScheduleAnyway` is relaxed | `preferences.go:44, 90-92` |
| Anti-affinity terms honor `namespaces` and `namespaceSelector` | `topology.go:526-531`, `buildNamespaceList` at `:540-561` |
| Existing pods' anti-affinity applies to new pods (inverse groups) | `topology.go:313-350` |
| Hostname anti-affinity on a new NodeClaim | `topologygroup.go:401` |

kube-scheduler behaves the same way for spread (namespace-scoped, hard only with `DoNotSchedule`) and for anti-affinity (symmetric for existing pods, and `namespaceSelector: {}` means all namespaces).

## Config

A driver's chart would render this ConfigMap from its values:

```yaml
mode: slots                  # off | spread | slots
driverName: ebs.csi.aws.com
defaultLimit: 4              # the driver's configured per-node limit; 0 = unlimited, no mutation
nodePoolLimits:              # per-NodePool overrides
  big-mem: 16
excludeNamespaces: []        # kube-system and the webhook namespace are always excluded
```

A pod's limit is the smallest finite limit among the NodePools it can land on. The NodePools come from `karpenter.sh/nodepool` in `nodeSelector`, or from `In` values in every required node affinity term. A pod that doesn't pin a NodePool gets the smallest configured limit.

## Layout

```
cmd/webhook          main: config, TLS bootstrap, HTTPS server
pkg/config           config and per-pod limit
pkg/volumes          PVC -> PV -> driver resolution
pkg/slots            slot allocator and PV/PVC annotation store
pkg/mutate           JSON patch for both modes
pkg/webhook          AdmissionReview handler (fails open)
pkg/certs            self-signed CA + serving cert in a Secret, caBundle injection
deploy/              Namespace, RBAC, ConfigMap, Deployment + ClusterIP Service, MutatingWebhookConfiguration
hack/                install, live test runner, teardown
```

- Build: `ko resolve -f deploy/deployment.yaml` with `.ko.yaml`.
- Tests: `go test ./...`. They use standard `testing`, are table-driven, and run against a fake clientset.

## TLS and security

- **Certificates.** On first start, the webhook creates a self-signed ECDSA P-256 CA and serving certificate, valid for 1 year. It stores them in a Secret so all replicas serve the same chain, and patches the CA into its own MutatingWebhookConfiguration. There is no rotation. A real chart should use cert-manager or Helm-generated certs.
- **Exposure.** The Service is ClusterIP only: no NodePort, LoadBalancer, Ingress, hostPort or hostNetwork. The container runs as non-root with a read-only root filesystem, no capabilities and RuntimeDefault seccomp.
- **RBAC.** get/list/patch on PVCs and PVs, for the slot annotation. get/list on StorageClasses. get/patch on its own MutatingWebhookConfiguration only. get on its own Secret, and create on Secrets in its namespace.
- **Known gap.** Unless kube-apiserver is configured with a client certificate for webhooks, any workload that can reach the pod IP can POST a fake AdmissionReview. It could learn which PV backs a PVC and trigger a slot-annotation write, but it can't change any pod. Ship a NetworkPolicy that allows ingress to 8443 only from the control plane.

## Live results

EBS with `volumeAttachLimit: 4`, a startup taint until the driver registers, Karpenter 1.15.3, one run per case.

| Case | off | spread | slots |
|---|---|---|---|
| 50 one-PV pods | 328 s, 15 nodes, 14 rounds | 70 s, 13 nodes, 2 rounds | 98 s, 14 nodes, 3 rounds |
| 20 pods on 1 PV + 30 one-PV pods | not run | not run | 71 s, 9 nodes, 2 rounds, sharers on 1 node |
| 25 + 25 one-PV pods, 2 namespaces | not run | 173 s, 16 nodes, 10 rounds, up to 8 pods planned per node | 81 s, 14 nodes, 3 rounds |

No node went over 4 distinct PVs in any run, because CSINode enforces the limit once a node exists. A wrong plan costs launch rounds and time instead.

## Status

Prototype. Not done: NetworkPolicy, cert rotation, multiple replicas with a PodDisruptionBudget, scale tests with many distinct volumes, and repeat runs.
