package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	jsonpatch "gopkg.in/evanphx/json-patch.v4"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	"csi-volume-slots-webhook/pkg/config"
	"csi-volume-slots-webhook/pkg/mutate"
	"csi-volume-slots-webhook/pkg/slots"
	tu "csi-volume-slots-webhook/pkg/testutil"
	"csi-volume-slots-webhook/pkg/volumes"
)

func newHandler(mode config.Mode, objs ...runtime.Object) (*Handler, *fake.Clientset) {
	for _, sc := range tu.Classes() {
		objs = append(objs, sc)
	}
	c := fake.NewClientset(objs...)
	cfg := config.Config{Mode: mode, DriverName: tu.Driver, DefaultLimit: 4, ExcludeNamespaces: []string{"kube-system", "csi-volume-slots"}}
	return &Handler{Config: cfg, Resolver: &volumes.Resolver{Client: c, Driver: tu.Driver}, Allocator: slots.NewAllocator(c, 4)}, c
}

func request(pod *corev1.Pod, op admissionv1.Operation) *admissionv1.AdmissionRequest {
	raw, _ := json.Marshal(pod)
	return &admissionv1.AdmissionRequest{
		UID: "u", Kind: metav1.GroupVersionKind{Version: "v1", Kind: "Pod"}, Namespace: pod.Namespace,
		Operation: op, Object: runtime.RawExtension{Raw: raw},
	}
}

func patched(t *testing.T, pod *corev1.Pod, resp *admissionv1.AdmissionResponse) *corev1.Pod {
	t.Helper()
	if !resp.Allowed {
		t.Fatal("pod denied; webhook must always allow")
	}
	if resp.Patch == nil {
		return pod
	}
	raw, _ := json.Marshal(pod)
	p, err := jsonpatch.DecodePatch(resp.Patch)
	if err != nil {
		t.Fatal(err)
	}
	out, err := p.Apply(raw)
	if err != nil {
		t.Fatal(err)
	}
	var got corev1.Pod
	_ = json.Unmarshal(out, &got)
	return &got
}

func TestReviewSkips(t *testing.T) {
	objs := []runtime.Object{tu.PV("pv-a", tu.Driver), tu.BoundPVC("ns", "a", "pv-a"), tu.BoundPVC("kube-system", "a", "pv-a"),
		tu.PV("pv-e", "ebs.csi.aws.com"), tu.BoundPVC("ns", "e", "pv-e"),
		tu.UnboundPVC("ns", "u1", tu.DriverClass), tu.UnboundPVC("ns", "u2", tu.DriverClass), tu.UnboundPVC("ns", "u3", tu.DriverClass), tu.UnboundPVC("ns", "u4", tu.DriverClass)}
	for name, tc := range map[string]struct {
		mode config.Mode
		pod  *corev1.Pod
		op   admissionv1.Operation
	}{
		"no volumes":       {config.ModeSlots, tu.Pod("ns", "p"), admissionv1.Create},
		"other driver":     {config.ModeSlots, tu.Pod("ns", "p", "e"), admissionv1.Create},
		"kube-system":      {config.ModeSlots, tu.Pod("kube-system", "p", "a"), admissionv1.Create},
		"update":           {config.ModeSlots, tu.Pod("ns", "p", "a"), admissionv1.Update},
		"mode off":         {config.ModeOff, tu.Pod("ns", "p", "a"), admissionv1.Create},
		"missing PVC":      {config.ModeSpread, tu.Pod("ns", "p", "nope"), admissionv1.Create},
		"too many volumes": {config.ModeSlots, tu.Pod("ns", "p", "a", "u1", "u2", "u3", "u4"), admissionv1.Create},
		"unlimited nodepool": {config.ModeSlots, func() *corev1.Pod {
			p := tu.Pod("ns", "p", "a")
			p.Spec.NodeSelector = map[string]string{config.NodePoolLabel: "open"}
			return p
		}(), admissionv1.Create},
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := newHandler(tc.mode, objs...)
			h.Config.NodePoolLimits = map[string]int{"open": 0}
			resp := h.Review(context.Background(), request(tc.pod, tc.op))
			if !resp.Allowed || resp.Patch != nil {
				t.Fatalf("allowed=%v patch=%s, want allowed with no patch", resp.Allowed, resp.Patch)
			}
		})
	}
}

func TestReviewSpread(t *testing.T) {
	h, _ := newHandler(config.ModeSpread, tu.PV("pv-a", tu.Driver), tu.BoundPVC("ns", "a", "pv-a"), tu.UnboundPVC("ns", "b", tu.DriverClass))
	pod := tu.Pod("ns", "p", "a", "b")
	got := patched(t, pod, h.Review(context.Background(), request(pod, admissionv1.Create)))
	if len(got.Spec.TopologySpreadConstraints) != 1 || got.Spec.TopologySpreadConstraints[0].MaxSkew != 2 {
		t.Fatalf("constraints %+v, want maxSkew 2 for 2 volumes at limit 4", got.Spec.TopologySpreadConstraints)
	}
}

func TestReviewSlotsSharedVolumeGetsSameLabel(t *testing.T) {
	h, c := newHandler(config.ModeSlots, tu.PV("pv-shared", tu.Driver), tu.BoundPVC("ns", "shared", "pv-shared"), tu.BoundPVC("other", "shared", "pv-shared"))
	p1, p2 := tu.Pod("ns", "p1", "shared"), tu.Pod("other", "p2", "shared")
	g1 := patched(t, p1, h.Review(context.Background(), request(p1, admissionv1.Create)))
	g2 := patched(t, p2, h.Review(context.Background(), request(p2, admissionv1.Create)))
	var k1, k2 string
	for k := range g1.Labels {
		k1 = k
	}
	for k := range g2.Labels {
		k2 = k
	}
	if k1 == "" || k1 != k2 || g1.Labels[k1] != "pv-shared" || g2.Labels[k2] != "pv-shared" {
		t.Fatalf("labels %v and %v, want the same slot label for one PV", g1.Labels, g2.Labels)
	}
	pv, _ := c.CoreV1().PersistentVolumes().Get(context.Background(), "pv-shared", metav1.GetOptions{})
	if _, ok := pv.Annotations[slots.Annotation]; !ok {
		t.Fatal("slot not persisted on PV")
	}
}

func TestReviewSlotsDryRun(t *testing.T) {
	h, c := newHandler(config.ModeSlots, tu.PV("pv-a", tu.Driver), tu.BoundPVC("ns", "a", "pv-a"))
	pod := tu.Pod("ns", "p", "a")
	req := request(pod, admissionv1.Create)
	dry := true
	req.DryRun = &dry
	got := patched(t, pod, h.Review(context.Background(), req))
	if got.Labels[mutate.SlotLabelKey(0)] == "" && got.Labels[mutate.SlotLabelKey(1)] == "" && got.Labels[mutate.SlotLabelKey(2)] == "" && got.Labels[mutate.SlotLabelKey(3)] == "" {
		t.Fatalf("dry run should still return the patch, labels %v", got.Labels)
	}
	pv, _ := c.CoreV1().PersistentVolumes().Get(context.Background(), "pv-a", metav1.GetOptions{})
	if _, ok := pv.Annotations[slots.Annotation]; ok {
		t.Fatal("dry run persisted a slot")
	}
}

func TestReviewAlreadyMutated(t *testing.T) {
	h, _ := newHandler(config.ModeSpread, tu.PV("pv-a", tu.Driver), tu.BoundPVC("ns", "a", "pv-a"))
	pod := tu.Pod("ns", "p", "a")
	pod.Annotations = map[string]string{mutate.MutatedAnnotate: "x"}
	if resp := h.Review(context.Background(), request(pod, admissionv1.Create)); resp.Patch != nil {
		t.Fatal("re-mutated a mutated pod")
	}
}

func TestServeHTTP(t *testing.T) {
	h, _ := newHandler(config.ModeSpread, tu.PV("pv-a", tu.Driver), tu.BoundPVC("ns", "a", "pv-a"))
	body, _ := json.Marshal(admissionv1.AdmissionReview{
		TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"},
		Request:  request(tu.Pod("ns", "p", "a"), admissionv1.Create),
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mutate", bytes.NewReader(body)))
	var out admissionv1.AdmissionReview
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Response == nil || out.Response.UID != "u" || !out.Response.Allowed || out.Response.PatchType == nil || out.APIVersion != "admission.k8s.io/v1" {
		t.Fatalf("response %+v", out)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mutate", bytes.NewReader([]byte("{"))))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad body code %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/mutate", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET code %d", rec.Code)
	}
}
