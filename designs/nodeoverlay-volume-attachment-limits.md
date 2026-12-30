# Karpenter - NodeOverlay Volume Attachment Limits

## Background

Karpenter plans how many volumes fit on a node from `InstanceType.VolumeAttachmentLimits`, a per-driver limit the cloud provider sets on each instance type (https://github.com/kubernetes-sigs/karpenter/pull/3202). When the scheduler adds a pod with persistent volumes to a NodeClaim, it drops instance types whose limit is lower than the number of distinct volumes on that NodeClaim, so extra pods spill onto another NodeClaim in the same pass. Once a node registers, the limit published in its CSINode takes precedence.

Some CSI drivers take their per-node limit from their own configuration rather than from the instance type:

* The EBS CSI driver accepts `--volume-attach-limit` (Helm and EKS add-on value `node.volumeAttachLimit`). Operators set it to reserve attachment slots for other devices or to cap blast radius.
* Network filesystem and FUSE-based drivers can cap volumes per node through a chart value (for example the EFS CSI driver's opt-in per-node volume limit). The cap is configuration, not a hardware property.

The cloud provider cannot know these values, so the instance type either has no limit for the driver or a hardware limit that is far too high. Karpenter learns the real limit only after a node registers and its CSINode reports it. A burst of pods that each mount one volume then scales out one round at a time: Karpenter packs pods onto a few NodeClaims, the nodes register and report a lower limit, the extra pods stay pending, and Karpenter launches the next batch. On a test cluster with an EBS limit of 4, 50 single-volume pods took over 5 minutes and 13 launch batches to schedule (see [Test Results](#test-results)).

## Use Cases

* Operators who set a driver's per-node volume limit in its configuration and want Karpenter to launch the right number of nodes in one pass.
* Driver charts that render their own NodeOverlay from the same values that configure the driver, one overlay per node group the driver configures differently.
* Correcting a cloud provider limit that is wrong for a given AMI, kernel or device layout.
* Nodes that launch with extra block devices or network interfaces attached (for example extra data volumes in the NodeClass), so fewer attach slots remain for CSI volumes than the cloud provider computes. The overlay lowers the limit for the NodePools that use that layout.

User data points:

* Scale-out rounds with a config-driven per-node limit: https://github.com/aws/karpenter-provider-aws/issues/9996, https://github.com/awslabs/mountpoint-s3-csi-driver/issues/1102
* Volume limit awareness before node registration, solved for cloud provider limits by #3202: https://github.com/kubernetes-sigs/karpenter/issues/2891
* EBS `volume-attach-limit` not respected at provisioning time: https://github.com/aws/karpenter-provider-aws/issues/3647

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
	// +kubebuilder:validation:Pattern:=`^[a-zA-Z0-9]([-a-zA-Z0-9]*[a-zA-Z0-9])?(\.[a-zA-Z0-9]([-a-zA-Z0-9]*[a-zA-Z0-9])?)*$`
	// +required
	Driver string `json:"driver,omitempty"`
	// +kubebuilder:validation:Minimum:=0
	// +required
	Limit *int32 `json:"limit,omitempty"`
}
```

A list of `{driver, limit}` rather than a map keeps the field consistent with Kubernetes API conventions (no maps of structs, room for more per-driver fields later) and lets CEL check uniqueness. `MaxLength: 63` and the pattern match the rule for `CSIDriver` names (a DNS-1123 subdomain, case-insensitive), so typos such as trailing whitespace are rejected at admission.

### Design sketch

![NodeOverlay volume attachment limits: data flow, and scale-out with and without an overlay](./images/nodeoverlay-volume-attachment-limits.png)

1. The NodeOverlay controller evaluates overlays by weight and writes each matched driver limit into the overlay store, keyed by NodePool and instance type. Nothing else reads the overlay objects.
2. `overlay.Decorate` wraps the cloud provider. When the `NodeOverlay` gate is on, `GetInstanceTypes` calls `ApplyAll`, which copies `InstanceType.VolumeAttachmentLimits` and merges the stored limits over it. The cloud provider's instance types are never mutated.
3. The scheduler is unchanged. `filterInstanceTypesByVolumeAttachmentLimits` drops instance types whose limit is below the NodeClaim's distinct volume count, so extra pods go to another NodeClaim in the same pass. In-flight NodeClaims and existing nodes that have not published the driver use the same value through `VolumeUsage.AddFallbackLimit`.
4. After registration the node's CSINode `allocatable.count` replaces the fallback, as it does for cloud provider limits today.

Without an overlay, a burst of single-volume pods is planned against the cloud provider's limit (or none), lands on too few NodeClaims, and each round waits for nodes to register and report the real limit. With an overlay, Karpenter launches `ceil(volumes / limit)` NodeClaims in one batch.

### Semantics

* **Absolute value.** `limit` is the number of volumes per node, not an offset from the cloud provider's value. See [Relative limit](#relative-limit-reserve-n-slots) for the alternative.
* **Override, per driver.** For each instance type an overlay matches, the listed drivers' limits replace `InstanceType.VolumeAttachmentLimits[driver]`. The overlay can lower or raise a cloud provider limit, or add one where the provider has none.
* **Unlisted drivers are unchanged.** They keep the cloud provider's value, or stay unlimited if the provider has none.
* **No "unlimited" value.** A driver with no limit from the cloud provider or any overlay is already treated as unlimited, so an overlay never needs to express it, and the API has no sentinel for it. `limit: 0` means no volumes of that driver fit, and pods that need one will not be scheduled onto those instance types. Drivers that use `0` in their own configuration to mean "no limit" should not render an overlay entry for that driver at all. A lower-weight overlay cannot remove a limit that a higher-weight overlay or the cloud provider set.
* **Registered nodes win.** Once a node registers and its CSINode publishes `allocatable.count` for the driver, Karpenter uses that, as it does today for cloud provider limits. The overlay covers in-flight NodeClaims and nodes that have not published the driver yet (the same fallback path the cloud provider limit uses). Clusters should keep using a startup taint for the driver so kube-scheduler does not bind pods before the driver registers.
* **CSINode can over-report.** In testing, the EBS CSI driver (v1.68.1) on an m5.xlarge with 3 extra data volumes in the NodeClass `blockDeviceMappings` still published 26 in its CSINode, the same as with none. Once such a node registers, kube-scheduler and Karpenter both use 26, so an overlay alone only fixes the first scale-out pass. For that layout, set the driver's own reservation (EBS `--reserved-volume-attachments` or `--volume-attach-limit`) and an overlay to the same net value.
* **Scope.** Like `capacity`, the limit applies at the instance type level. If an overlay's requirements match any offering of an instance type, the limit applies to the whole instance type for that NodePool. Select a NodePool with `karpenter.sh/nodepool`; there is no NodeClass selector, since each NodePool references one NodeClass.
* **No disruption.** Creating, changing or deleting an overlay does not drift or disrupt nodes. It changes later provisioning and consolidation decisions only.
* **Consolidation.** Consolidation simulations read the same overlaid instance types, so replacements are planned with the overlay limit.
* **Visibility.** NodeClaims planned from instance types with an overlaid limit get the annotation `karpenter.sh/volume-attachment-limits-overlay-applied: "true"`, like the existing `karpenter.sh/price-overlay-applied` and `karpenter.sh/capacity-overlay-applied`.

### Conflict Resolution

Volume attachment limits use the same weight ordering as `capacity`:

* Overlays are evaluated from highest to lowest weight. The first overlay to set a driver's limit for an instance type wins; lower-weight overlays only fill in drivers that are not set yet.
* Two overlays of the same weight that set different limits for the same driver on the same instance type conflict. The overlay evaluated second is marked `ValidationSucceeded=False` with reason `Conflict` and none of its fields are applied, as for any other conflict.

```
$ kubectl get nodeoverlays -o custom-columns=NAME:.metadata.name,WEIGHT:.spec.weight,LIMIT:.spec.volumeAttachmentLimits[0].limit,VALID:...,REASON:...
NAME                    WEIGHT   LIMIT   VALID   REASON
ebs-volume-limit        10       4       False   Conflict
ebs-volume-limit-other  10       8       True    ValidationSucceeded
```

Overlays of equal weight are ordered by name, later in the alphabet first, so `ebs-volume-limit-other` is applied and `ebs-volume-limit` is rejected.

**Difference from `capacity` and `price`.** Equal values at the same weight don't conflict for volume attachment limits. That differs from both existing fields today: `capacity` treats any two same-weight overlays that set the same resource as a conflict, and `price`/`priceAdjustment` treats any two same-weight overlays that touch the same offering as a conflict, even when the values match. Volume attachment limits only conflict when the values differ. Same-weight overlays that agree are both `ValidationSucceeded=True` and the shared value is applied. A driver chart and an operator, or two charts installed per node group, can then declare the same limit independently without picking weights. Matching values are a common case here because the limit comes from one configuration value that several renderers read, while capacity and price values are usually authored once.

This change does not touch the `capacity` or `price` conflict code. Open question for reviewers:

1. Keep the value-aware rule for `volumeAttachmentLimits` only, and document the difference.
2. Align all three fields on the value-aware rule in a follow-up before NodeOverlay beta. This relaxes validation, so overlays that are `Conflict` today would start applying.
3. Use the strict rule here for parity. That changes one comparison in `isVolumeAttachmentLimitUpdateConflicting` and one test.

### Validation

* CEL: each `driver` is a CSI driver name of at most 63 characters and unique within the list, and `limit` is at least 0. At most 32 entries.
* Runtime validation repeats the same checks, so clusters that skip CRD validation still mark a bad overlay `ValidationSucceeded=False` with reason `RuntimeValidation`.
* Driver names are not checked against installed `CSIDriver` objects. An overlay for a driver that is not installed has no effect, since no pod's volumes resolve to it.

### Feature Gate

The field is part of the NodeOverlay API and is honored only when the `NodeOverlay` feature gate is on. With the gate off, overlays are ignored and the cloud provider limits are used unchanged.

### Interaction with NodeClass status updates (#3736)

https://github.com/kubernetes-sigs/karpenter/issues/3736 reports that overlay adjustments are not recalculated when only a NodeClass's status changes, because the controller's global `GenerationChangedPredicate` drops status-only updates. https://github.com/kubernetes-sigs/karpenter/pull/3793 scopes the predicate to the NodeOverlay and NodePool watches.

* Volume attachment limits are stored per NodePool and instance type name, not per offering requirements, so the stale offering key part of #3736 does not apply to them.
* Which instance types an overlay matches is still computed from offerings at reconcile time, like `capacity`. An overlay whose requirements only match offerings that appear later (a new zone or capacity reservation from NodeClass status) is not applied to that instance type until the next reconcile. #3793 fixes that for all fields.
* The two changes touch neighboring lines in `controller.go` but do not conflict textually, and the full NodeOverlay suite passes with both applied.

### Documentation

* Add a "Volume attachment limits" section to the NodeOverlay concept page (`website/content/en/preview/concepts/nodeoverlays.md` in karpenter-provider-aws) with the example above, the semantics list and the conflict difference from `capacity`.
* Update the `NodeOverlay` feature gate help text (done in this change).

## Alternatives Considered

### Do nothing; use a topology spread constraint

Workloads can add a hostname topology spread constraint with `maxSkew` equal to the limit. It reaches the same node count (see [Test Results](#test-results)), but every workload must know the per-node limit, it only counts that workload's own pods, and it breaks when several workloads share nodes.

### Cloud provider limits only

The cloud provider could read the driver's configuration, for example from the EKS add-on or the driver's Helm values. Each provider would need driver-specific code for every driver, self-managed installs would not be covered, and the limit can differ per node group inside one NodePool.

### Learn the limit from registered nodes

Karpenter could remember the CSINode limit reported by nodes of a NodePool and instance type and plan new NodeClaims with it.

* The first burst is still blind, which is the case this proposal targets.
* The learned value goes stale when the driver's configuration changes. Drivers often roll their node DaemonSet with `OnDelete`, so old and new nodes report different limits for a while.
* One NodePool can span nodes that run differently configured driver DaemonSets, so a single learned value per NodePool and instance type is wrong.
* It adds per-cluster state that consolidation and restarts must agree on.

### Read the limit from the driver's DaemonSet

The driver chart would stamp the limit on its node DaemonSet's pod template (for example an annotation mapping driver to limit). Karpenter already simulates which DaemonSets land on each NodePool and instance type, so it could take the smallest declared limit from the compatible DaemonSets.

* Single source of truth. The limit lives on the object whose placement determines it and cannot drift from its node selector.
* Honors tolerations, which overlays do not model.
* Requires a new cross-project contract (annotation name and format) that every driver chart must adopt, and wider scheduler changes: the volume limit check moves into the per-DaemonSet-group loop, and existing nodes need the same simulation.

This is a reasonable follow-up. NodeOverlay is the smaller change, works for any driver without chart changes, and covers operator-set limits that no DaemonSet annotates. If the DaemonSet contract lands later, the precedence would be CSINode, then DaemonSet, then NodeOverlay, then cloud provider.

### Relative limit (reserve N slots)

The overlay could subtract slots from the cloud provider's value (`reserved: 2`, or a `limitAdjustment` like `priceAdjustment`) instead of setting an absolute limit. That fits nodes that reserve a fixed number of slots for extra devices, because one overlay covers instance types whose maximum attachments differ. It needs a rule for drivers the cloud provider has no value for, and it does not fit config-driven drivers, whose limit is a fixed number. This proposal starts with the absolute field; a relative field can be added later without changing it.

### Express the limit as `capacity`

An overlay could add an extended resource per driver through the existing `capacity` field. Pods do not request that resource, so the scheduler would never count it, and Karpenter's volume limit check reads `VolumeAttachmentLimits`, not capacity. Making this work would mean changing every workload's pod spec.

### Model volume slots as DRA devices

Drivers could publish volume slots as DRA devices and have pods claim one per volume. PVC-based pods create no ResourceClaims, so this changes every workload, and Karpenter's DRA device templates come from the cloud provider rather than from drivers, so it does not remove the need to declare the limit ahead of time. Related DRA work on node capacity held per device (https://github.com/kubernetes/enhancements/issues/6352) targets node resources, not attach counts.

## Open Questions

1. Should a relative field (reserve N slots) ship alongside the absolute `limit`?
2. Same-weight conflict rule: see [Conflict Resolution](#conflict-resolution).
3. Should a registered node's CSINode always win, or should Karpenter use the smaller of the CSINode and overlay values so an operator can cap a driver that over-reports? Over-reporting happens in practice (see [Semantics](#semantics)), but taking the minimum would only fix Karpenter's view; kube-scheduler would still bind past it.

## Test Plan

* API (`pkg/apis/v1alpha1`): CEL accepts valid limits and rejects a duplicate driver, an empty driver, a missing limit and a negative limit.
* Store (`pkg/controllers/nodeoverlay/store_test.go`): override of a listed driver keeps unlisted drivers, adding a limit to an instance type with none, higher weight wins, same-weight different values conflict, same-weight equal values do not.
* Controller (`pkg/controllers/nodeoverlay/suite_test.go`): overlay applies only to the selected NodePool, higher weight wins, same-weight disagreement marks the second overlay `Conflict` and applies the winner's value, same-weight agreement passes.
* API: CEL and runtime validation reject driver names that are not CSI driver names, and accept 32 entries but not 33.
* Scheduling (`pkg/controllers/provisioning/scheduling/suite_test.go`): an overlay lowers a limit of 26 to 4 and 50 single-volume pods get 13 NodeClaims in one scheduling loop, each with the applied annotation. Without the store change the same spec gets 2.
* Mutation check: removing the store apply block fails the scheduling spec and 6 of the 9 NodeOverlay volume limit specs (the conflict specs do not go through apply).
* E2E lives in the provider repo (`test/suites/storage`), using the EBS CSI driver with a lowered `--volume-attach-limit` as the config-driven driver: one-pass planning, a driver the cloud provider does not know, weight precedence, NodePool scoping, gate off, and consolidation not packing past the limit. A kwok-based suite cannot exercise CSINode limits.

## Test Results

Test cluster: EKS, EBS CSI driver with `node.volumeAttachLimit: 4`, one NodePool limited to 2 to 8 vCPU on-demand instances with a startup taint for the EBS driver. Workload: one StatefulSet with `podManagementPolicy: Parallel`, 50 replicas, each with its own 1Gi WaitForFirstConsumer PVC. The cloud provider reports EBS limits of about 26 to 31 for these instance types. One run each.

| Run | All pods Running | NodeClaims | Launch batches | Pods per node |
|---|---|---|---|---|
| Patched build, no overlay | 323 s | 14 | 13 | 4 on 11 nodes, 2 on 3 |
| Patched build, overlay `ebs.csi.aws.com: 4` on the NodePool | 71 s | 13 | 2 (3.8 s apart) | 4 on 11 nodes, 3 on 2 |
| Patched build, overlay present, `NodeOverlay` gate off | 283 s | 15 | 14 | 4 on 9 nodes, 3 on 2, 2 on 4 |

Without the overlay, Karpenter planned with the cloud provider's limit and launched one or two nodes per round as each new node reported 4 in its CSINode. With the overlay, Karpenter created 4 NodeClaims and then 9 more 3.8 seconds later, as the remaining pods became provisionable, all before any node registered. That is the minimum of 13 nodes for 50 volumes at 4 per node, and it matches the topology spread workaround, which took 71 s on the same cluster. With the feature gate off the overlay had no effect.

## Launch Scope

* Alpha, behind the existing `NodeOverlay` feature gate. The field is optional and additive, so existing overlays and stored objects are unchanged and no conversion is needed.
* Applies to provisioning and to consolidation simulations, which use the same instance types.
* No metrics changes. Conflicts surface through the existing `ValidationSucceeded` condition, and use through the NodeClaim annotation.

### Graduation impact

NodeOverlay is tracked for beta in https://github.com/kubernetes-sigs/karpenter/issues/3039, and `designs/node-overlay.md` ties graduation to adoption and feedback rather than a fixed timeline. This field does not block or change that path:

* It adds no new feature gate and changes no existing field, so the existing beta work items are unaffected.
* It does add API surface to review at beta: the list shape, the `limit` type and range, and the same-weight conflict rule above, which differs from `capacity` and `price` (see the open question in [Conflict Resolution](#conflict-resolution)).
* If it lands shortly before NodeOverlay graduates, maintainers can either carry it into the beta API, or hold it out of the first beta version until it has had an alpha release of feedback. Either way it does not need its own gate.
