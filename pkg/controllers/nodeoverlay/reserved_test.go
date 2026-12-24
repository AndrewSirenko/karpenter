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

package nodeoverlay

import (
	"context"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/apis/v1alpha1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/fake"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	"sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
	testv1alpha1 "sigs.k8s.io/karpenter/pkg/test/v1alpha1"
)

type lockedCloudProvider struct {
	*fake.CloudProvider
	mu            sync.RWMutex
	instanceTypes []*cloudprovider.InstanceType
	calls         int
}

func (l *lockedCloudProvider) GetInstanceTypes(_ context.Context, _ *v1.NodePool) ([]*cloudprovider.InstanceType, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	return l.instanceTypes, nil
}

func (l *lockedCloudProvider) callCount() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.calls
}

func (l *lockedCloudProvider) set(its []*cloudprovider.InstanceType) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.instanceTypes = its
}

var _ = Describe("Reserved Offerings", func() {
	odPrices := map[string]float64{"m6g.medium": 0.0385, "m7g.medium": 0.0408, "m8g.medium": 0.0449}
	reservedReqs := scheduling.NewRequirements(scheduling.NewRequirement(v1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, v1.CapacityTypeReserved))

	instanceTypes := func(withReservations bool) []*cloudprovider.InstanceType {
		return lo.Map([]string{"m6g.medium", "m7g.medium", "m8g.medium"}, func(name string, _ int) *cloudprovider.InstanceType {
			offerings := []cloudprovider.Offering{{
				Available:  true,
				Compatible: true,
				Requirements: scheduling.NewLabelRequirements(map[string]string{
					v1.CapacityTypeLabelKey:  v1.CapacityTypeOnDemand,
					corev1.LabelTopologyZone: "test-zone-1",
				}),
				Price: odPrices[name],
			}}
			if withReservations {
				offerings = append(offerings, cloudprovider.Offering{
					Available:           true,
					Compatible:          true,
					ReservationCapacity: 1,
					Requirements: scheduling.NewLabelRequirements(map[string]string{
						v1.CapacityTypeLabelKey:         v1.CapacityTypeReserved,
						corev1.LabelTopologyZone:        "test-zone-1",
						testv1alpha1.LabelReservationID: "cr-" + name,
					}),
					Price: odPrices[name] / 10_000_000.0,
				})
			}
			return fake.NewInstanceType(name, fake.WithOfferings(offerings...))
		})
	}
	overlays := func() []*v1alpha1.NodeOverlay {
		return []*v1alpha1.NodeOverlay{
			test.NodeOverlay(v1alpha1.NodeOverlay{Spec: v1alpha1.NodeOverlaySpec{
				Requirements:    []v1alpha1.NodeSelectorRequirement{{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"m6g.medium"}}},
				PriceAdjustment: new("+20%"),
				Weight:          new(int32(10)),
			}}),
			test.NodeOverlay(v1alpha1.NodeOverlay{Spec: v1alpha1.NodeOverlaySpec{
				Requirements:    []v1alpha1.NodeSelectorRequirement{{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"m8g.medium"}}},
				PriceAdjustment: new("+50%"),
				Weight:          new(int32(10)),
			}}),
		}
	}
	cheapestReserved := func(its []*cloudprovider.InstanceType) string {
		return cloudprovider.InstanceTypes(its).OrderByPrice(reservedReqs)[0].Name
	}

	It("should apply price overlays to reserved offerings after the next reconcile", func() {
		cloudProvider.InstanceTypes = instanceTypes(false)
		ExpectApplied(ctx, env.Client, nodePool, overlays()[0], overlays()[1])
		ExpectReconciled(ctx, nodeOverlayController, reconcile.Request{})

		cloudProvider.InstanceTypes = instanceTypes(true)
		its, err := cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())
		its, err = nodeOverlayController.instanceTypeStore.ApplyAll(nodePool.Name, its)
		Expect(err).ToNot(HaveOccurred())
		Expect(cheapestReserved(its)).To(Equal("m6g.medium"))

		ExpectReconciled(ctx, nodeOverlayController, reconcile.Request{})
		its, err = cloudProvider.GetInstanceTypes(ctx, nodePool)
		Expect(err).ToNot(HaveOccurred())
		its, err = nodeOverlayController.instanceTypeStore.ApplyAll(nodePool.Name, its)
		Expect(err).ToNot(HaveOccurred())
		Expect(cheapestReserved(its)).To(Equal("m7g.medium"))
	})
	It("should apply price overlays to reserved offerings discovered through a NodeClass status update", func() {
		overlayStore := NewInstanceTypeStore()
		cp := &lockedCloudProvider{CloudProvider: cloudProvider}
		cp.set(instanceTypes(false))
		nodeClass := test.NodeClass()
		ExpectApplied(ctx, env.Client, nodePool, nodeClass, overlays()[0], overlays()[1])

		mgr, err := manager.New(env.Config, manager.Options{
			Scheme:                 env.Client.Scheme(),
			Metrics:                metricsserver.Options{BindAddress: "0"},
			HealthProbeBindAddress: "0",
			Controller:             config.Controller{SkipNameValidation: new(true)},
		})
		Expect(err).ToNot(HaveOccurred())
		Expect(NewController(env.Clock, env.Client, cp, overlayStore, cluster).Register(ctx, mgr)).To(Succeed())
		mgrCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(done)
			Expect(mgr.Start(mgrCtx)).To(Succeed())
		}()
		defer func() { cancel(); <-done }()

		applied := func() []*cloudprovider.InstanceType {
			cp.mu.RLock()
			its := cp.instanceTypes
			cp.mu.RUnlock()
			its, err := overlayStore.ApplyAll(nodePool.Name, its)
			if err != nil {
				return nil
			}
			return its
		}
		Eventually(func(g Gomega) {
			its := applied()
			g.Expect(its).To(HaveLen(3))
			m6g, _ := lo.Find(its, func(it *cloudprovider.InstanceType) bool { return it.Name == "m6g.medium" })
			g.Expect(m6g.Offerings[0].Price).To(BeNumerically("~", 0.0385*1.2))
		}).WithTimeout(10 * time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			calls := cp.callCount()
			g.Consistently(cp.callCount).WithTimeout(time.Second).Should(Equal(calls))
		}).WithTimeout(10 * time.Second).Should(Succeed())

		cp.set(instanceTypes(true))
		stored := nodeClass.DeepCopy()
		nodeClass.StatusConditions().SetTrue("CapacityReservationsReady")
		Expect(env.Client.Status().Patch(ctx, nodeClass, client.MergeFrom(stored))).To(Succeed())

		Eventually(func() string {
			its := applied()
			if len(its) == 0 {
				return ""
			}
			return cheapestReserved(its)
		}).WithTimeout(5 * time.Second).Should(Equal("m7g.medium"))
	})
})
