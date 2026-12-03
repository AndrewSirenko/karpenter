package slots

import (
	"context"
	"errors"
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	tu "csi-volume-slots-webhook/pkg/testutil"
	"csi-volume-slots-webhook/pkg/volumes"
)

func bound(name string) (volumes.Volume, []runtime.Object) {
	pv := "pv-" + name
	return volumes.Volume{ID: pv, Namespace: "ns", PVCName: name, PVName: pv},
		[]runtime.Object{tu.PV(pv, tu.Driver), tu.BoundPVC("ns", name, pv)}
}

func unbound(name string) (volumes.Volume, []runtime.Object) {
	return volumes.Volume{ID: "pvc-uid-" + name, Namespace: "ns", PVCName: name},
		[]runtime.Object{tu.UnboundPVC("ns", name, tu.DriverClass)}
}

func setup(n int, mk func(string) (volumes.Volume, []runtime.Object)) ([]volumes.Volume, *fake.Clientset) {
	var vols []volumes.Volume
	var objs []runtime.Object
	for i := 0; i < n; i++ {
		v, o := mk(fmt.Sprintf("v%02d", i))
		vols = append(vols, v)
		objs = append(objs, o...)
	}
	return vols, fake.NewClientset(objs...)
}

func annotation(t *testing.T, c *fake.Clientset, v volumes.Volume) (string, bool) {
	t.Helper()
	var meta metav1.ObjectMeta
	if v.PVName != "" {
		pv, err := c.CoreV1().PersistentVolumes().Get(context.Background(), v.PVName, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		meta = pv.ObjectMeta
	} else {
		pvc, err := c.CoreV1().PersistentVolumeClaims(v.Namespace).Get(context.Background(), v.PVCName, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		meta = pvc.ObjectMeta
	}
	s, ok := meta.Annotations[Annotation]
	return s, ok
}

func TestAssignDistinctSlotsForOnePod(t *testing.T) {
	vols, c := setup(4, bound)
	a := NewAllocator(c, 4)
	got, err := a.Assign(context.Background(), vols, 4, true)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int]bool{}
	for i, s := range got {
		if s < 0 || s >= 4 || seen[s] {
			t.Fatalf("slots %v are not distinct in [0,4)", got)
		}
		seen[s] = true
		if ann, ok := annotation(t, c, vols[i]); !ok || ann != fmt.Sprint(s) {
			t.Fatalf("PV %s annotation = %q,%v, want %d", vols[i].PVName, ann, ok, s)
		}
	}
}

func TestAssignBalancesSingleVolumePods(t *testing.T) {
	vols, c := setup(50, bound)
	a := NewAllocator(c, 4)
	count := make([]int, 4)
	for _, v := range vols {
		got, err := a.Assign(context.Background(), []volumes.Volume{v}, 4, true)
		if err != nil {
			t.Fatal(err)
		}
		count[got[0]]++
	}
	for s, n := range count {
		if n < 12 || n > 13 {
			t.Fatalf("slot %d has %d volumes, want 12 or 13 (counts %v)", s, n, count)
		}
	}
}

func TestAssignIsStable(t *testing.T) {
	vols, c := setup(3, bound)
	a := NewAllocator(c, 4)
	first, err := a.Assign(context.Background(), vols, 4, true)
	if err != nil {
		t.Fatal(err)
	}
	// A fresh allocator (restart, other replica) reads the stored slots.
	b := NewAllocator(c, 4)
	if err := b.Resync(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i, v := range vols {
		got, err := b.Assign(context.Background(), []volumes.Volume{v}, 4, true)
		if err != nil {
			t.Fatal(err)
		}
		if got[0] != first[i] {
			t.Fatalf("volume %s moved from slot %d to %d", v.ID, first[i], got[0])
		}
	}
}

func TestAssignUnboundWritesPVCAndCarriesOverToPV(t *testing.T) {
	v, objs := unbound("data")
	c := fake.NewClientset(objs...)
	a := NewAllocator(c, 4)
	got, err := a.Assign(context.Background(), []volumes.Volume{v}, 4, true)
	if err != nil {
		t.Fatal(err)
	}
	if ann, ok := annotation(t, c, v); !ok || ann != fmt.Sprint(got[0]) {
		t.Fatalf("PVC annotation = %q,%v, want %d", ann, ok, got[0])
	}
	// The PVC binds to the PV external-provisioner names pvc-<uid>.
	pvc, _ := c.CoreV1().PersistentVolumeClaims("ns").Get(context.Background(), "data", metav1.GetOptions{})
	pvc.Spec.VolumeName = v.ID
	if _, err := c.CoreV1().PersistentVolumeClaims("ns").Update(context.Background(), pvc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CoreV1().PersistentVolumes().Create(context.Background(), tu.PV(v.ID, tu.Driver), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	b := NewAllocator(c, 4)
	again, err := b.Assign(context.Background(), []volumes.Volume{{ID: v.ID, Namespace: "ns", PVCName: "data", PVName: v.ID}}, 4, true)
	if err != nil {
		t.Fatal(err)
	}
	if again[0] != got[0] {
		t.Fatalf("slot changed after binding: %d -> %d", got[0], again[0])
	}
}

func TestAssignDryRunDoesNotWrite(t *testing.T) {
	vols, c := setup(1, bound)
	a := NewAllocator(c, 4)
	if _, err := a.Assign(context.Background(), vols, 4, false); err != nil {
		t.Fatal(err)
	}
	if _, ok := annotation(t, c, vols[0]); ok {
		t.Fatal("dry run wrote the annotation")
	}
	for _, act := range c.Actions() {
		if act.GetVerb() == "patch" {
			t.Fatalf("dry run issued %v", act)
		}
	}
}

func TestAssignTooMany(t *testing.T) {
	vols, c := setup(5, bound)
	if _, err := NewAllocator(c, 4).Assign(context.Background(), vols, 4, true); !errors.Is(err, ErrTooMany) {
		t.Fatalf("err = %v, want ErrTooMany", err)
	}
}

func TestAssignCollision(t *testing.T) {
	vols, c := setup(2, bound)
	for _, v := range vols {
		pv, _ := c.CoreV1().PersistentVolumes().Get(context.Background(), v.PVName, metav1.GetOptions{})
		pv.Annotations = map[string]string{Annotation: "1"}
		_, _ = c.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{})
	}
	if _, err := NewAllocator(c, 4).Assign(context.Background(), vols, 4, true); !errors.Is(err, ErrCollision) {
		t.Fatalf("err = %v, want ErrCollision", err)
	}
}

// Another writer (a second replica) stores slot 3 between our read and our
// patch. Our patch hits a conflict, and the stored slot wins.
func TestAssignRaceOtherWriterWins(t *testing.T) {
	vols, c := setup(1, bound)
	v := vols[0]
	raced := false
	c.PrependReactor("patch", "persistentvolumes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if raced {
			return false, nil, nil
		}
		raced = true
		pv, _ := c.Tracker().Get(schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumes"}, "", v.PVName)
		p := pv.(*corev1.PersistentVolume).DeepCopy()
		p.Annotations = map[string]string{Annotation: "3"}
		_ = c.Tracker().Update(schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumes"}, p, "")
		return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "persistentvolumes"}, v.PVName, fmt.Errorf("rv changed"))
	})
	got, err := NewAllocator(c, 4).Assign(context.Background(), vols, 4, true)
	if err != nil {
		t.Fatal(err)
	}
	if !raced || got[0] != 3 {
		t.Fatalf("slot = %d (raced=%v), want the other writer's 3", got[0], raced)
	}
}

func TestAssignLimitSmallerThanSize(t *testing.T) {
	vols, c := setup(2, bound)
	pv, _ := c.CoreV1().PersistentVolumes().Get(context.Background(), vols[0].PVName, metav1.GetOptions{})
	pv.Annotations = map[string]string{Annotation: "5"}
	_, _ = c.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{})
	got, err := NewAllocator(c, 8).Assign(context.Background(), vols, 2, true)
	if err != nil {
		t.Fatal(err)
	}
	if got[0] != 1 || got[1] != 0 {
		t.Fatalf("slots = %v, want [1 0] (5 mod 2 = 1, the other takes 0)", got)
	}
}
