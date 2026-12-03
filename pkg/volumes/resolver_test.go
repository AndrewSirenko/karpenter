package volumes

import (
	"context"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	tu "csi-volume-slots-webhook/pkg/testutil"
)

func client(objs ...runtime.Object) *fake.Clientset {
	for _, sc := range tu.Classes() {
		objs = append(objs, sc)
	}
	return fake.NewClientset(objs...)
}

func TestResolve(t *testing.T) {
	c := client(
		tu.PV("pv-csi-a", tu.Driver), tu.BoundPVC("ns", "a", "pv-csi-a"),
		tu.PV("pv-csi-b", tu.Driver), tu.BoundPVC("ns", "b", "pv-csi-b"),
		tu.PV("pv-ebs", "ebs.csi.aws.com"), tu.BoundPVC("ns", "ebs", "pv-ebs"),
		tu.UnboundPVC("ns", "pending-csi", tu.DriverClass),
		tu.UnboundPVC("ns", "pending-ebs", tu.EBSClass),
		tu.BoundPVC("ns", "lost", "pv-gone"),
	)
	r := &Resolver{Client: c, Driver: tu.Driver}
	tests := map[string]struct {
		claims []string
		want   []Volume
	}{
		"no volumes":                              {nil, []Volume{}},
		"bound driver PV":                             {[]string{"a"}, []Volume{{ID: "pv-csi-a", Namespace: "ns", PVCName: "a", PVName: "pv-csi-a"}}},
		"other driver is skipped":                 {[]string{"ebs"}, []Volume{}},
		"unbound uses StorageClass":               {[]string{"pending-csi"}, []Volume{{ID: "pvc-uid-pending-csi", Namespace: "ns", PVCName: "pending-csi"}}},
		"unbound other StorageClass":              {[]string{"pending-ebs"}, []Volume{}},
		"missing PVC is skipped":                  {[]string{"nope", "a"}, []Volume{{ID: "pv-csi-a", Namespace: "ns", PVCName: "a", PVName: "pv-csi-a"}}},
		"missing PV with static class is skipped": {[]string{"lost"}, []Volume{}},
		"same PVC twice counts once":              {[]string{"a", "a"}, []Volume{{ID: "pv-csi-a", Namespace: "ns", PVCName: "a", PVName: "pv-csi-a"}}},
		"two PVs sorted by ID": {[]string{"b", "ebs", "a"}, []Volume{
			{ID: "pv-csi-a", Namespace: "ns", PVCName: "a", PVName: "pv-csi-a"},
			{ID: "pv-csi-b", Namespace: "ns", PVCName: "b", PVName: "pv-csi-b"},
		}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := r.Resolve(context.Background(), "ns", tu.Pod("ns", "p", tc.claims...))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Resolve = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestResolveMissingPVFallsBackToStorageClass(t *testing.T) {
	pvc := tu.UnboundPVC("ns", "x", tu.DriverClass)
	pvc.Spec.VolumeName = "pv-not-yet-visible"
	r := &Resolver{Client: client(pvc), Driver: tu.Driver}
	got, err := r.Resolve(context.Background(), "ns", tu.Pod("ns", "p", "x"))
	if err != nil {
		t.Fatal(err)
	}
	want := []Volume{{ID: "pvc-uid-x", Namespace: "ns", PVCName: "x"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Resolve = %+v, want %+v", got, want)
	}
}

func TestResolveSkipsEphemeral(t *testing.T) {
	p := tu.Pod("ns", "p")
	p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: "e", VolumeSource: corev1.VolumeSource{Ephemeral: &corev1.EphemeralVolumeSource{}}})
	got, err := (&Resolver{Client: client(), Driver: tu.Driver}).Resolve(context.Background(), "ns", p)
	if err != nil || len(got) != 0 {
		t.Fatalf("Resolve = %v, %v; want none", got, err)
	}
}
