package mutate

import (
	"encoding/json"
	"strings"
	"testing"

	jsonpatch "gopkg.in/evanphx/json-patch.v4"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"

	tu "csi-volume-slots-webhook/pkg/testutil"
)

func apply(t *testing.T, pod *corev1.Pod, ops []Op) *corev1.Pod {
	t.Helper()
	raw, _ := json.Marshal(pod)
	p, _ := json.Marshal(ops)
	patch, err := jsonpatch.DecodePatch(p)
	if err != nil {
		t.Fatal(err)
	}
	out, err := patch.Apply(raw)
	if err != nil {
		t.Fatalf("applying %s: %v", p, err)
	}
	var got corev1.Pod
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	return &got
}

func TestSpreadMaxSkew(t *testing.T) {
	for _, tc := range []struct{ limit, k, skew int }{{4, 1, 4}, {4, 2, 2}, {4, 3, 1}, {5, 2, 2}, {16, 3, 5}} {
		pod := tu.Pod("ns", "p")
		ops, ok := Spread(pod, tc.limit, tc.k)
		if !ok {
			t.Fatalf("limit %d k %d: not ok", tc.limit, tc.k)
		}
		got := apply(t, pod, ops)
		tsc := got.Spec.TopologySpreadConstraints
		if len(tsc) != 1 || int(tsc[0].MaxSkew) != tc.skew || tsc[0].WhenUnsatisfiable != corev1.DoNotSchedule || tsc[0].TopologyKey != HostnameKey {
			t.Fatalf("limit %d k %d: constraints %+v, want hostname DoNotSchedule maxSkew %d", tc.limit, tc.k, tsc, tc.skew)
		}
		if got.Labels[SpreadLabel] != "true" {
			t.Fatalf("label missing: %v", got.Labels)
		}
		sel, _ := metav1.LabelSelectorAsSelector(tsc[0].LabelSelector)
		if !sel.Matches(labels.Set(got.Labels)) {
			t.Fatal("spread selector does not select the pod itself")
		}
	}
}

func TestSpreadTooManyVolumes(t *testing.T) {
	if _, ok := Spread(tu.Pod("ns", "p"), 4, 5); ok {
		t.Fatal("want not ok when k > limit")
	}
}

func TestSpreadKeepsExistingFields(t *testing.T) {
	pod := tu.Pod("ns", "p")
	pod.Labels = map[string]string{"app": "x"}
	pod.Annotations = map[string]string{"a": "b"}
	pod.Spec.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{MaxSkew: 1, TopologyKey: "zone", WhenUnsatisfiable: corev1.ScheduleAnyway}}
	ops, _ := Spread(pod, 4, 1)
	got := apply(t, pod, ops)
	if got.Labels["app"] != "x" || got.Annotations["a"] != "b" || len(got.Spec.TopologySpreadConstraints) != 2 {
		t.Fatalf("existing fields lost: %+v %+v", got.ObjectMeta, got.Spec.TopologySpreadConstraints)
	}
}

// Builds the slot terms for pods and checks them the way the schedulers do: a
// term on pod A selects pod B if B holds the same slot with another volume.
func TestSlotsAntiAffinitySemantics(t *testing.T) {
	mk := func(name string, ids []string, slots []int) *corev1.Pod {
		p := tu.Pod("ns", name)
		return apply(t, p, Slots(p, ids, slots, 4))
	}
	a := mk("a", []string{"pv-1"}, []int{0})
	sharer := mk("sharer", []string{"pv-1"}, []int{0})
	rival := mk("rival", []string{"pv-2"}, []int{0})
	other := mk("other", []string{"pv-3"}, []int{1})
	multi := mk("multi", []string{"pv-4", "pv-1"}, []int{2, 0})

	selects := func(from, to *corev1.Pod) bool {
		for _, term := range from.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution {
			if term.TopologyKey != HostnameKey || term.NamespaceSelector == nil || len(term.NamespaceSelector.MatchLabels)+len(term.NamespaceSelector.MatchExpressions) != 0 {
				t.Fatalf("term %+v must be hostname with namespaceSelector {}", term)
			}
			sel, err := metav1.LabelSelectorAsSelector(term.LabelSelector)
			if err != nil {
				t.Fatal(err)
			}
			if sel.Matches(labels.Set(to.Labels)) {
				return true
			}
		}
		return false
	}
	for _, tc := range []struct {
		from, to *corev1.Pod
		repel    bool
	}{
		{a, sharer, false}, {a, rival, true}, {rival, a, true}, {a, other, false},
		{multi, a, false}, {multi, rival, true}, {a, multi, false}, {other, multi, false}, {a, a, false},
	} {
		if got := selects(tc.from, tc.to); got != tc.repel {
			t.Errorf("%s repels %s = %v, want %v", tc.from.Name, tc.to.Name, got, tc.repel)
		}
	}
	if multi.Labels[SlotLabelKey(2)] != "pv-4" || multi.Labels[SlotLabelKey(0)] != "pv-1" {
		t.Fatalf("labels %v", multi.Labels)
	}
	if !strings.HasPrefix(multi.Annotations[MutatedAnnotate], "slots limit=4") {
		t.Fatalf("annotation %v", multi.Annotations)
	}
}

func TestSlotsAppendsToExistingAntiAffinity(t *testing.T) {
	pod := tu.Pod("ns", "p")
	pod.Labels = map[string]string{"app": "x"}
	pod.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{TopologyKey: "zone"}}}}
	got := apply(t, pod, Slots(pod, []string{"a", "b"}, []int{0, 1}, 4))
	if n := len(got.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution); n != 3 {
		t.Fatalf("got %d terms, want 3", n)
	}
	if got.Labels["app"] != "x" || got.Labels[SlotLabelKey(1)] != "b" {
		t.Fatalf("labels %v", got.Labels)
	}

	pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{}}
	got = apply(t, pod, Slots(pod, []string{"a"}, []int{0}, 4))
	if got.Spec.Affinity.NodeAffinity == nil || len(got.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution) != 1 {
		t.Fatalf("affinity %+v", got.Spec.Affinity)
	}
}

func TestLabelValue(t *testing.T) {
	long := "pv-" + strings.Repeat("x", 100)
	for _, id := range []string{"pv-1", "pvc-0b7d0b6c-5d8e-4a3e-9c1f-2f3a4b5c6d7e", long, "has:colon", "-leading"} {
		v := LabelValue(id)
		if errs := validation.IsValidLabelValue(v); len(errs) > 0 {
			t.Fatalf("LabelValue(%q) = %q invalid: %v", id, v, errs)
		}
	}
	if LabelValue("pv-1") != "pv-1" {
		t.Fatal("short valid name must pass through")
	}
	if LabelValue(long) == LabelValue(long+"y") {
		t.Fatal("hash collision on different names")
	}
}
