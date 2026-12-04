# Karpenter - NodeOverlay Volume Attachment Limits

## Background

Karpenter plans how many volumes fit on a node from `InstanceType.VolumeAttachmentLimits`, a per-driver limit the cloud provider sets on each instance type (https://github.com/kubernetes-sigs/karpenter/pull/3202). When the scheduler adds a pod with persistent volumes to a NodeClaim, it drops instance types whose limit is lower than the number of distinct volumes on that NodeClaim, so extra pods spill onto another NodeClaim in the same pass. Once a node registers, the limit published in its CSINode takes precedence.

Some CSI drivers take their per-node limit from their own configuration rather than from the instance type:

* The EBS CSI driver accepts `--volume-attach-limit` (Helm and EKS add-on value `node.volumeAttachLimit`). Operators set it to reserve attachment slots for other devices or to cap blast radius.
* FUSE- and proxy-based drivers (for example EFS, object storage mounters, NFS-style drivers) run a userspace process per volume and cap volumes per node to bound that process's memory. The cap is a chart value, not a hardware property.

The cloud provider cannot know these values, so the instance type either has no limit for the driver or a hardware limit that is far too high. Karpenter learns the real limit only after a node registers and its CSINode reports it. A burst of pods that each mount one volume then scales out one round at a time: Karpenter packs pods onto a few NodeClaims, the nodes register and report a lower limit, the extra pods stay pending, and Karpenter launches the next batch. On a test cluster with an EBS limit of 4, 50 single-volume pods took over 5 minutes and 14 separate launches to schedule (see [Test Results](#test-results)).

## Use Cases

* Operators who set a driver's `volumeAttachLimit` or `maxVolumesPerNode` and want Karpenter to launch the right number of nodes in one pass.
* Driver charts that render their own NodeOverlay from the same values that configure the driver, one overlay per node group the driver configures differently.
* Correcting a cloud provider limit that is wrong for a given AMI, kernel or device layout.

## Proposal

Add `spec.volumeAttachmentLimits` to NodeOverlay. Each entry names a CSI driver and the number of its volumes a node can attach.

```yaml
apiVersion: karpenter.sh/v1alpha1
kind: NodeOverlay
metadata:
  name: ebs-volume-limit
spec:
  weight: 10
  requirements:
  - key: karpenter.sh/nodepool
    operator: In
    values: ["stateful"]
  volumeAttachmentLimits:
  - driver: ebs.csi.aws.com   # CSI driver name, as in CSINode
    limit: 4                  # volumes per node, >= 0
```

```go
type NodeOverlaySpec struct {
	...
	// +kubebuilder:validation:XValidation:message="driver must be unique",rule="self.all(x, self.exists_one(y, y.driver == x.driver))"
	// +kubebuilder:validation:MaxItems:=32
	// +listType=atomic
	// +optional
	VolumeAttachmentLimits []VolumeAttachmentLimit `json:"volumeAttachmentLimits,omitempty"`
}

type VolumeAttachmentLimit struct {
	// +kubebuilder:validation:MinLength:=1
	// +kubebuilder:validation:MaxLength:=63
	// +required
	Driver string `json:"driver,omitempty"`
	// +kubebuilder:validation:Minimum:=0
	// +required
	Limit *int32 `json:"limit,omitempty"`
}
```

### Semantics

* **Override, per driver.** For each instance type an overlay matches, the listed drivers' limits replace `InstanceType.VolumeAttachmentLimits[driver]`. The overlay can lower or raise a cloud provider limit, or add one where the provider has none.
* **Unlisted drivers are unchanged.** They keep the cloud provider's value, or stay unlimited if the provider has none.
* **No "unlimited" value.** A driver with no limit from the cloud provider or any overlay is already treated as unlimited, so an overlay never needs to express it. `limit: 0` means no volumes of that driver fit, and pods that need one will not be scheduled onto those instance types. Drivers that use `0` in their own configuration to mean "no limit" (for example a Helm value `maxVolumesPerNode: 0`) should not render an overlay entry for that driver at all.
* **Registered nodes win.** Once a node registers and its CSINode publishes `allocatable.count` for the driver, Karpenter uses that, as it does today for cloud provider limits. The overlay only covers in-flight NodeClaims and nodes that have not published the driver yet. Clusters should keep using a startup taint for the driver so kube-scheduler does not bind pods before the driver registers.
* **Scope.** Like `capacity`, the limit applies at the instance type level. If an overlay's requirements match any offering of an instance type, the limit applies to the whole instance type for that NodePool.

### Conflict Resolution

Volume attachment limits follow the same weight rules as `capacity`:

* Overlays are evaluated from highest to lowest weight. The first overlay to set a driver's limit for an instance type wins; lower-weight overlays only fill in drivers that are not set yet.
* Two overlays of the same weight that set different limits for the same driver on the same instance type conflict. The overlay evaluated second is marked `ValidationSucceeded=False` with reason `Conflict` and is not applied. Same-weight overlays that agree on a driver's limit do not conflict.

```
$ kubectl get nodeoverlays -o custom-columns=NAME:.metadata.name,WEIGHT:.spec.weight,LIMIT:.spec.volumeAttachmentLimits[0].limit,VALID:...,REASON:...
NAME                    WEIGHT   LIMIT   VALID   REASON
ebs-volume-limit        10       4       False   Conflict
ebs-volume-limit-other  10       8       True    ValidationSucceeded
```

Overlays of equal weight are ordered by name, later in the alphabet first, so `ebs-volume-limit-other` is applied and `ebs-volume-limit` is rejected. This matches how `capacity` conflicts are resolved today. Unlike `capacity`, two same-weight overlays that set the same driver to the same limit are not a conflict, so a driver chart and an operator can declare the same value independently.

### Validation

* CEL: each `driver` is non-empty and unique within the list, and `limit` is at least 0. At most 32 entries.
* Runtime validation repeats the same checks, so clusters that skip CRD validation still mark a bad overlay `ValidationSucceeded=False` with reason `RuntimeValidation`.

### Feature Gate

The field is part of the NodeOverlay API and is honored only when the `NodeOverlay` feature gate is on. With the gate off, overlays are ignored and the cloud provider limits are used unchanged.

## Alternatives Considered

### Learn the limit from registered nodes

Karpenter could remember the CSINode limit reported by nodes of a NodePool and instance type and plan new NodeClaims with it.

* The first burst is still blind, which is the case this proposal targets.
* The learned value goes stale when the driver's configuration changes. Drivers often roll their node DaemonSet with `OnDelete`, so old and new nodes report different limits for a while.
* One NodePool can span nodes that run differently configured driver DaemonSets, so a single learned value per NodePool and instance type is wrong.
* It adds per-cluster state that consolidation and restarts must agree on.

### Read the limit from the driver's DaemonSet

The driver chart would stamp the limit on its node DaemonSet's pod template (for example an annotation mapping driver to limit). Karpenter already simulates which DaemonSets land on each NodePool and instance type (`buildDaemonOverheadGroups`), so it could take the smallest declared limit from the compatible DaemonSets.

* Single source of truth. The limit lives on the object whose placement determines it and cannot drift from its node selector.
* Honors tolerations, which overlays do not model.
* Requires a new cross-project contract (annotation name and format) that every driver chart must adopt, and wider scheduler changes: the volume limit check moves into the per-DaemonSet-group loop, and existing nodes need the same simulation.

This is a reasonable follow-up. NodeOverlay is the smaller change, works for any driver without chart changes, and covers operator-set limits that no DaemonSet annotates. If the DaemonSet contract lands later, the precedence would be CSINode, then DaemonSet, then NodeOverlay, then cloud provider.

### Pod overhead for CSI volumes (upstream KEP)

For drivers whose per-node cap stands in for per-volume memory, a CSIDriver could declare the CPU and memory each volume costs, and admission would add it to `pod.spec.overhead`. Every scheduler and autoscaler already honors pod overhead.

* Addresses the root cause for memory-bound drivers and needs no Karpenter change.
* Does not help hard attachment limits such as EBS, where the cap is a device count, not memory.
* Needs a Kubernetes enhancement and years of rollout before clusters can rely on it.

### Model volume slots as DRA devices or extended resources

Drivers could publish volume slots as DRA devices or an extended resource and have pods request one per volume. This changes every workload's pod spec, and Karpenter's DRA device templates come from the cloud provider rather than from drivers, so it does not remove the need to declare the limit ahead of time.

## Test Results

Test cluster: EKS, EBS CSI driver with `node.volumeAttachLimit: 4`, one NodePool limited to 2 to 8 vCPU on-demand instances with a startup taint for the EBS driver. Workload: one StatefulSet with `podManagementPolicy: Parallel`, 50 replicas, each with its own 1Gi WaitForFirstConsumer PVC. The cloud provider reports EBS limits of about 26 to 31 for these instance types.

| Run | All pods Running | NodeClaims | Launch batches | Pods per node |
|---|---|---|---|---|
| Patched build, no overlay | 323 s | 14 | 13 | 4 on 11 nodes, 2 on 3 |
| Patched build, overlay `ebs.csi.aws.com: 4` on the NodePool | 71 s | 13 | 2 (3.8 s apart) | 4 on 11 nodes, 3 on 2 |
| Patched build, overlay present, `NodeOverlay` gate off | 283 s | 15 | 14 | 4 on 9 nodes, 3 on 2, 2 on 4 |

Without the overlay, Karpenter planned with the cloud provider's limit and launched one or two nodes per round as each new node reported 4 in its CSINode. With the overlay, Karpenter created 4 NodeClaims and then 9 more 3.8 seconds later, as the remaining pods became provisionable, all before any node registered. That is the minimum of 13 nodes for 50 volumes at 4 per node, and it matches a hand-written workaround (a hostname topology spread constraint with `maxSkew` equal to the limit), which took 71 s on the same cluster. With the feature gate off the overlay had no effect.

Unit tests cover the store override and precedence, same-weight conflicts in the NodeOverlay controller, CEL and runtime validation, and a scheduling test where an overlay lowers a limit of 26 to 4 and 50 single-volume pods get 13 nodes in one scheduling loop (2 nodes without the store change).

## Launch Scope

* Alpha, behind the existing `NodeOverlay` feature gate.
* Applies to provisioning and to consolidation simulations, which use the same instance types.
* No metrics changes. Conflicts surface through the existing `ValidationSucceeded` condition.
