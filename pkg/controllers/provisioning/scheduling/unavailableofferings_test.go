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

package scheduling_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/fake"
	"sigs.k8s.io/karpenter/pkg/controllers/dynamicresources/deviceallocation"
	"sigs.k8s.io/karpenter/pkg/controllers/provisioning"
	"sigs.k8s.io/karpenter/pkg/controllers/provisioning/scheduling"
	"sigs.k8s.io/karpenter/pkg/events"
	pscheduling "sigs.k8s.io/karpenter/pkg/scheduling"
	"sigs.k8s.io/karpenter/pkg/state/virtualpods"
	"sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

var _ = Describe("UnavailableOfferings", func() {
	var recorder *test.EventRecorder
	var provisioner *provisioning.Provisioner
	var nodePool *v1.NodePool

	offering := func(capacityType, zone string, available bool) *cloudprovider.Offering {
		return &cloudprovider.Offering{
			Available:  available,
			Compatible: true,
			Price:      1,
			Requirements: pscheduling.NewLabelRequirements(map[string]string{
				v1.CapacityTypeLabelKey:  capacityType,
				corev1.LabelTopologyZone: zone,
			}),
		}
	}
	// Offerings are marked unavailable after the instance type is built, as the provider's unavailable offerings cache
	// does, so the instance type's zone and capacity type requirements still include them.
	instanceType := func(name, cpu string, offerings ...*cloudprovider.Offering) *cloudprovider.InstanceType {
		it := fake.NewInstanceType(name,
			fake.WithResources(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse("16Gi")}),
			fake.WithOfferings(lo.Map(offerings, func(o *cloudprovider.Offering, _ int) cloudprovider.Offering {
				available := lo.FromPtr(o)
				available.Available = true
				return available
			})...),
		)
		for i, o := range offerings {
			it.Offerings[i].Available = o.Available
		}
		return it
	}
	podEvents := func() []events.Event {
		return lo.Filter(recorder.Events(), func(e events.Event, _ int) bool {
			_, ok := e.InvolvedObject.(*corev1.Pod)
			return ok && e.Reason == events.UnavailableOfferings
		})
	}
	nodePoolEvents := func() []events.Event {
		return lo.Filter(recorder.Events(), func(e events.Event, _ int) bool {
			_, ok := e.InvolvedObject.(*v1.NodePool)
			return ok && e.Reason == events.UnavailableOfferings
		})
	}

	BeforeEach(func() {
		recorder = test.NewEventRecorder()
		provisioner = provisioning.NewProvisioner(env.Client, recorder, cloudProvider, cluster, env.Clock, deviceallocation.NewController(env.Client), virtualpods.NewVirtualPodCache(env.Client), nil)
		nodePool = test.NodePool(v1.NodePool{Spec: v1.NodePoolSpec{Template: v1.NodeClaimTemplate{Spec: v1.NodeClaimTemplateSpec{
			Requirements: []v1.NodeSelectorRequirementWithMinValues{
				{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"narrow"}},
			},
		}}}})
		cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{
			instanceType("narrow", "4",
				offering(v1.CapacityTypeOnDemand, "test-zone-1", false),
				offering(v1.CapacityTypeOnDemand, "test-zone-2", false),
			),
			instanceType("other", "4",
				offering(v1.CapacityTypeOnDemand, "test-zone-1", true),
			),
		}
	})

	It("should emit an event on the pod and the NodePool when every compatible offering is unavailable", func() {
		ExpectApplied(ctx, env.Client, nodePool)
		pod := test.UnschedulablePod()
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, provisioner, pod)
		ExpectNotScheduled(ctx, env.Client, pod)

		evts := podEvents()
		Expect(evts).To(HaveLen(1))
		Expect(evts[0].Type).To(Equal(corev1.EventTypeWarning))
		Expect(evts[0].InvolvedObject.(*corev1.Pod).UID).To(Equal(pod.UID))
		Expect(evts[0].RateLimiter).To(BeIdenticalTo(scheduling.PodUnavailableOfferingsRateLimiter))
		Expect(evts[0].Message).To(Equal("Pod only matches offerings that are unavailable, likely due to insufficient capacity: " +
			"NodePool " + nodePool.Name + " has 2 (narrow/on-demand/test-zone-1, narrow/on-demand/test-zone-2). " +
			"To schedule now, allow more instance types, zones or capacity types in the NodePool or the pod's scheduling requirements"))

		npEvts := nodePoolEvents()
		Expect(npEvts).To(HaveLen(1))
		Expect(npEvts[0].InvolvedObject.(*v1.NodePool).Name).To(Equal(nodePool.Name))
		Expect(npEvts[0].Message).To(Equal("1 pending pod(s) only match offerings in this NodePool that are unavailable, likely due to insufficient capacity: " +
			"2 (narrow/on-demand/test-zone-1, narrow/on-demand/test-zone-2). To schedule them, allow more instance types, zones or capacity types"))
	})
	It("should emit an event when the pod's requirements only match unavailable offerings of an otherwise available NodePool", func() {
		cloudProvider.InstanceTypes[0].Offerings[1].Available = true
		ExpectApplied(ctx, env.Client, nodePool)
		pod := test.UnschedulablePod(test.PodOptions{NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-1"}})
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, provisioner, pod)
		ExpectNotScheduled(ctx, env.Client, pod)

		evts := podEvents()
		Expect(evts).To(HaveLen(1))
		Expect(evts[0].Message).To(ContainSubstring("NodePool " + nodePool.Name + " has 1 (narrow/on-demand/test-zone-1)"))
	})
	It("should not emit an event when a compatible offering is still available", func() {
		cloudProvider.InstanceTypes[0].Offerings[1].Available = true
		ExpectApplied(ctx, env.Client, nodePool)
		pod := test.UnschedulablePod()
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, provisioner, pod)
		ExpectScheduled(ctx, env.Client, pod)
		Expect(podEvents()).To(BeEmpty())
		Expect(nodePoolEvents()).To(BeEmpty())
	})
	It("should not emit an event when no instance type fits the pod", func() {
		ExpectApplied(ctx, env.Client, nodePool)
		pod := test.UnschedulablePod(test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("64")},
		}})
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, provisioner, pod)
		ExpectNotScheduled(ctx, env.Client, pod)
		Expect(recorder.Calls(events.FailedScheduling)).To(Equal(1))
		Expect(podEvents()).To(BeEmpty())
	})
	It("should not emit an event when the unavailable offerings are incompatible with the NodeClass", func() {
		for _, o := range cloudProvider.InstanceTypes[0].Offerings {
			o.Compatible = false
		}
		ExpectApplied(ctx, env.Client, nodePool)
		pod := test.UnschedulablePod()
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, provisioner, pod)
		ExpectNotScheduled(ctx, env.Client, pod)
		Expect(podEvents()).To(BeEmpty())
	})
	It("should not emit an event when the pod doesn't tolerate the NodePool's taints", func() {
		nodePool.Spec.Template.Spec.Taints = []corev1.Taint{{Key: "dedicated", Value: "gpu", Effect: corev1.TaintEffectNoSchedule}}
		ExpectApplied(ctx, env.Client, nodePool)
		pod := test.UnschedulablePod()
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, provisioner, pod)
		ExpectNotScheduled(ctx, env.Client, pod)
		Expect(podEvents()).To(BeEmpty())
	})
	It("should stop emitting the event once the NodePool allows an available instance type", func() {
		ExpectApplied(ctx, env.Client, nodePool)
		pod := test.UnschedulablePod()
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, provisioner, pod)
		ExpectNotScheduled(ctx, env.Client, pod)
		Expect(podEvents()).To(HaveLen(1))

		recorder.Reset()
		nodePool.Spec.Template.Spec.Requirements[0].Values = []string{"narrow", "other"}
		ExpectApplied(ctx, env.Client, nodePool)
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, provisioner, pod)
		ExpectScheduled(ctx, env.Client, pod)
		Expect(podEvents()).To(BeEmpty())
		Expect(nodePoolEvents()).To(BeEmpty())
	})
})
