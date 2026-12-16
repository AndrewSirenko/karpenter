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

package scenarios

import (
	"errors"
	"time"

	. "github.com/onsi/gomega"

	"sigs.k8s.io/karpenter/test/suites/performancev2/perf"
)

// OverlappedCreateDelay is how long every launch takes in PodsOverlappedCreate, about a real launch call plus
// registration.
const OverlappedCreateDelay = 30 * time.Second

// Question: How much memory and CPU does Karpenter hold while many launches are in flight at once?
//
// KWOK launches return at once, so the other scenarios never have many NodeClaims inside Create together. Real
// launch calls take seconds, and every in-flight Create holds what it allocated until it returns. Here every launch
// takes OverlappedCreateDelay, through the provider's LaunchDelay.
var PodsOverlappedCreate = perf.Scenario{
	Name:     "podsOverlappedCreate",
	Group:    "pods",
	Question: "How much memory and CPU does Karpenter hold while many launches are in flight at once?",
	Summary:  "The pods scale-out (900m/3100Mi and 3500m/28Gi on one NodePool) with every launch held 30s in the cloud provider's Create, so a whole round of NodeClaims is in flight together.",
	Vectors:  map[perf.Vector]int{perf.VectorPods: 1000},
	Phases: []perf.PhaseSpec{
		{Name: "scaleOut", Summary: "N pending pods until all are healthy while every launch waits in Create: heap and CPU per in-flight NodeClaim (max_launching_nodeclaims)."},
	},
	Requires: func(p *perf.Provider) error {
		if p.LaunchDelay == nil {
			return errors.New("needs Provider.LaunchDelay to slow launches")
		}
		return nil
	},
	Run: func(r *perf.Run) {
		half := r.Size(perf.VectorPods) / 2
		small := r.Deployment("small", half, "900m", "3100Mi")
		large := r.Deployment("large", half, "3500m", "28Gi")
		r.Provider.LaunchDelay(r.NodePool, r.NodeClass, OverlappedCreateDelay)

		r.Create(r.NodeClass, r.NodePool)
		r.AwaitNodePoolsReady(5 * time.Minute)
		scaleOut := r.StartPhase("scaleOut")
		r.Create(small, large)
		rep := scaleOut.AwaitScaleOut(r.Replicas(), 20*time.Minute)
		if rep == nil || rep.Nodes < 2 {
			return
		}
		Expect(rep.Timeline.MaxLaunchingNodeClaims).To(BeNumerically(">", 1), "launches didn't overlap in Create, so the provider's LaunchDelay had no effect")
	},
}
