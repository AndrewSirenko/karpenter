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
	"fmt"
	"runtime"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/metrics"
)

// providerLabels mimics the instance type labels a cloud provider such as AWS registers as well-known.
var providerLabels = []string{
	"example.com/instance-category", "example.com/instance-family", "example.com/instance-generation",
	"example.com/instance-size", "example.com/instance-cpu", "example.com/instance-cpu-manufacturer",
	"example.com/instance-cpu-sustained-clock-speed-mhz", "example.com/instance-memory",
	"example.com/instance-ebs-bandwidth", "example.com/instance-network-bandwidth",
	"example.com/instance-gpu-name", "example.com/instance-gpu-manufacturer", "example.com/instance-gpu-count",
	"example.com/instance-gpu-memory", "example.com/instance-accelerator-name",
	"example.com/instance-accelerator-manufacturer", "example.com/instance-accelerator-count",
	"example.com/instance-hypervisor", "example.com/instance-encryption-in-transit-supported",
	"example.com/instance-local-nvme", "example.com/instance-capability-flex",
}

var benchInit sync.Once

func benchNodes(n int) []*state.StateNode {
	benchInit.Do(func() {
		v1.WellKnownLabels.Insert(providerLabels...)
		initializeMetricsOnce.Do(initializeMetrics)
	})
	return footprintNodes(n)
}

// footprintNodes makes n running nodes that carry every well-known label and seven resources.
func footprintNodes(n int) []*state.StateNode {
	rl := corev1.ResourceList{
		corev1.ResourceCPU:              resource.MustParse("16"),
		corev1.ResourceMemory:           resource.MustParse("64Gi"),
		corev1.ResourcePods:             resource.MustParse("110"),
		corev1.ResourceEphemeralStorage: resource.MustParse("100Gi"),
		"hugepages-1Gi":                 resource.MustParse("0"),
		"hugepages-2Mi":                 resource.MustParse("0"),
		"example.com/pod-eni":           resource.MustParse("38"),
	}
	alloc := corev1.ResourceList{}
	for k, v := range rl {
		q := v.DeepCopy()
		if k == corev1.ResourceCPU || k == corev1.ResourceMemory {
			q.Sub(resource.MustParse("1"))
		}
		alloc[k] = q
	}
	nodes := make([]*state.StateNode, n)
	for i := range nodes {
		labels := map[string]string{}
		for k := range v1.WellKnownLabels {
			labels[k] = fmt.Sprintf("value-%d", i%7)
		}
		labels[v1.NodePoolLabelKey] = "default"
		sn := state.NewNode()
		sn.Node = &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("bench-node-%d", i), Labels: labels},
			Status:     corev1.NodeStatus{Phase: corev1.NodeRunning, Capacity: rl.DeepCopy(), Allocatable: alloc.DeepCopy()},
		}
		nodes[i] = sn
	}
	return nodes
}

func benchMetricsMap(nodes []*state.StateNode) map[string][]*metrics.StoreMetric {
	m := make(map[string][]*metrics.StoreMetric, len(nodes))
	for _, n := range nodes {
		m[client.ObjectKeyFromObject(n.Node).String()] = buildMetrics(n)
	}
	return m
}

func heapAlloc() uint64 {
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc
}

// BenchmarkNodeMetricsRetained reports the heap the node metrics store and its prometheus series keep per node.
func BenchmarkNodeMetricsRetained(b *testing.B) {
	const n = 1000
	nodes := benchNodes(n)
	var perNode float64
	for b.Loop() {
		store := metrics.NewStore()
		before := heapAlloc()
		store.ReplaceAll(benchMetricsMap(nodes))
		after := heapAlloc()
		perNode = float64(after-before) / n
		b.StopTimer()
		store.ReplaceAll(map[string][]*metrics.StoreMetric{})
		b.StartTimer()
	}
	b.ReportMetric(perNode, "retained-B/node")
	runtime.KeepAlive(nodes)
}

// BenchmarkNodeMetricsReconcile measures one steady state refresh of the node metrics for 1000 nodes.
func BenchmarkNodeMetricsReconcile(b *testing.B) {
	nodes := benchNodes(1000)
	store := metrics.NewStore()
	store.ReplaceAll(benchMetricsMap(nodes))
	b.ReportAllocs()
	for b.Loop() {
		store.ReplaceAll(benchMetricsMap(nodes))
	}
	b.StopTimer()
	store.ReplaceAll(map[string][]*metrics.StoreMetric{})
}
