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

package node

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"k8s.io/apimachinery/pkg/util/sets"

	"sigs.k8s.io/karpenter/pkg/metrics"
)

// Node metrics are kept for every node, so their cost grows with the cluster. These budgets make a change to that cost
// deliberate: a new per-node series, a new fixed dimension, or label maps built per series fail here first. Each series
// holds a prometheus label pair per dimension, so it costs about 100 bytes per dimension per node.
const (
	footprintNodeCount = 200
	// Series per resource type per node: allocatable, system overhead, and pod and daemonset requests and limits.
	maxSeriesPerResource = 6
	// Dimensions on every per-node series besides the well-known labels: node_name, phase, managed and resource_type.
	maxFixedDimensions = 4
	maxAllocsPerNode   = 150
	maxRetainedPerNode = 32 * 1024
)

var _ = Describe("Node Metrics Footprint", func() {
	It("should not add per-node series without updating the budget", func() {
		n := footprintNodes(1)[0]
		series := buildMetrics(n)
		resourceTypes := sets.New(lo.FilterMap(series, func(m *metrics.StoreMetric, _ int) (string, bool) {
			r, ok := m.Labels[metrics.ResourceTypeLabel]
			return r, ok
		})...)
		Expect(len(series)).To(BeNumerically("<=", maxSeriesPerResource*resourceTypes.Len()+1))
	})
	It("should not add per-node dimensions without updating the budget", func() {
		n := footprintNodes(1)[0]
		wellKnown := sets.New(lo.Values(getWellKnownLabels())...)
		for _, m := range buildMetrics(n) {
			fixed := lo.Reject(lo.Keys(m.Labels), func(k string, _ int) bool { return wellKnown.Has(k) })
			Expect(len(fixed)).To(BeNumerically("<=", maxFixedDimensions), "fixed dimensions %v", fixed)
		}
	})
	It("should stay within the allocation budget for a refresh", func() {
		nodes := footprintNodes(footprintNodeCount)
		store := metrics.NewStore()
		DeferCleanup(func() { store.ReplaceAll(map[string][]*metrics.StoreMetric{}) })
		store.ReplaceAll(benchMetricsMap(nodes))
		allocs := testing.AllocsPerRun(3, func() { store.ReplaceAll(benchMetricsMap(nodes)) })
		AddReportEntry("allocs per node per refresh", allocs/footprintNodeCount)
		Expect(allocs / footprintNodeCount).To(BeNumerically("<=", maxAllocsPerNode))
	})
	It("should stay within the retained memory budget", func() {
		nodes := footprintNodes(footprintNodeCount)
		store := metrics.NewStore()
		DeferCleanup(func() { store.ReplaceAll(map[string][]*metrics.StoreMetric{}) })
		before := heapAlloc()
		store.ReplaceAll(benchMetricsMap(nodes))
		retained := float64(int64(heapAlloc())-int64(before)) / footprintNodeCount
		AddReportEntry("retained bytes per node", retained)
		Expect(retained).To(BeNumerically("<=", maxRetainedPerNode))
	})
})
