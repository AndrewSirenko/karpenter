/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package scheduling

import (
	"context"
	"fmt"
	"sort"

	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/log"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	"sigs.k8s.io/karpenter/pkg/utils/resources"
)

// NodePoolUnavailableOfferings lists the offerings of a NodePool that are compatible with a pod but unavailable, when
// none of the NodePool's offerings compatible with the pod are launchable.
type NodePoolUnavailableOfferings struct {
	NodePool *v1.NodePool
	// Offerings are formatted as instance-type/capacity-type/zone and sorted.
	Offerings []string
}

// unavailableOfferings returns, for each failed pod, the NodePools where the pod's requirements and resource requests
// match offerings that exist and are compatible with the NodeClass, but every such offering is unavailable (e.g. ICE,
// zonal shift). These pods would schedule if that capacity came back, so the fix is a more flexible NodePool or pod.
func (s *Scheduler) unavailableOfferings(podErrors map[*corev1.Pod]error) map[*corev1.Pod][]NodePoolUnavailableOfferings {
	result := map[*corev1.Pod][]NodePoolUnavailableOfferings{}
	var templates []*NodeClaimTemplate
	for p, err := range podErrors {
		if IsReservedOfferingError(err) || IsDRAError(err) || isVirtualBufferPod(p) {
			continue
		}
		podData, ok := s.cachedPodData[p.UID]
		if !ok {
			continue
		}
		if templates == nil {
			templates = lo.Map(s.nodePools, func(np *v1.NodePool, _ int) *NodeClaimTemplate { return NewNodeClaimTemplate(np) })
		}
		for i, np := range s.nodePools {
			if offerings := s.unavailableOfferingsForNodePool(p, podData, templates[i]); len(offerings) > 0 {
				result[p] = append(result[p], NodePoolUnavailableOfferings{NodePool: np, Offerings: offerings})
			}
		}
	}
	return result
}

func (s *Scheduler) unavailableOfferingsForNodePool(p *corev1.Pod, podData *PodData, nct *NodeClaimTemplate) []string {
	if err := scheduling.Taints(nct.Spec.Taints).ToleratesPod(p); err != nil {
		return nil
	}
	base := scheduling.NewRequirements(nct.Requirements.Values()...)
	if err := base.Compatible(podData.Requirements, scheduling.AllowUndefinedWellKnownLabels); err != nil {
		return nil
	}
	base.Add(podData.Requirements.Values()...)
	alternatives := podData.VolumeRequirements
	if len(alternatives) == 0 {
		alternatives = []scheduling.Requirements{nil}
	}
	unavailable := sets.New[string]()
	for _, alt := range alternatives {
		requirements := base
		if alt != nil {
			if err := base.Compatible(alt, scheduling.AllowUndefinedWellKnownLabels); err != nil {
				continue
			}
			requirements = scheduling.NewRequirements(base.Values()...)
			requirements.Add(alt.Values()...)
		}
		for _, it := range s.instanceTypes[nct.NodePoolName] {
			if !compatible(it, requirements) || !resources.Fits(podData.Requests, it.Allocatable()) {
				continue
			}
			for _, o := range it.Offerings {
				if !requirements.IsCompatible(o.Requirements, scheduling.AllowUndefinedWellKnownLabels) ||
					!it.Requirements.IsCompatible(o.Requirements, scheduling.AllowUndefinedWellKnownLabels) {
					continue
				}
				if o.Launchable() {
					return nil
				}
				if o.Compatible && !o.Available {
					unavailable.Insert(fmt.Sprintf("%s/%s/%s", it.Name, o.CapacityType(), o.Zone()))
				}
			}
		}
	}
	return sets.List(unavailable)
}

func (r Results) recordUnavailableOfferings(ctx context.Context, recorder events.Recorder) {
	type nodePoolSummary struct {
		nodePool  *v1.NodePool
		pods      int
		offerings sets.Set[string]
	}
	summaries := map[string]*nodePoolSummary{}
	for p, nodePools := range r.UnavailableOfferings {
		recorder.Publish(PodUnavailableOfferingsEvent(p, nodePools))
		for _, u := range nodePools {
			summary, ok := summaries[u.NodePool.Name]
			if !ok {
				summary = &nodePoolSummary{nodePool: u.NodePool, offerings: sets.New[string]()}
				summaries[u.NodePool.Name] = summary
			}
			summary.pods++
			summary.offerings.Insert(u.Offerings...)
		}
	}
	names := lo.Keys(summaries)
	sort.Strings(names)
	for _, name := range names {
		summary := summaries[name]
		offerings := sets.List(summary.offerings)
		log.FromContext(ctx).WithValues("NodePool", klog.KObj(summary.nodePool), "pod-count", summary.pods, "unavailable-offerings", offerings).
			Info("pending pod(s) only match unavailable offerings, consider a more flexible nodepool")
		recorder.Publish(NodePoolUnavailableOfferingsEvent(summary.nodePool, summary.pods, offerings))
	}
}
