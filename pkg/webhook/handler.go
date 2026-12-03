// Package webhook serves the pod mutating admission endpoint. Every error path
// admits the pod unchanged (fail open).
package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"csi-volume-slots-webhook/pkg/config"
	"csi-volume-slots-webhook/pkg/mutate"
	"csi-volume-slots-webhook/pkg/slots"
	"csi-volume-slots-webhook/pkg/volumes"
)

const maxBody = 3 << 20

type Handler struct {
	Config    config.Config
	Resolver  *volumes.Resolver
	Allocator *slots.Allocator
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		http.Error(w, "reading body", http.StatusBadRequest)
		return
	}
	var review admissionv1.AdmissionReview
	if err := json.Unmarshal(body, &review); err != nil || review.Request == nil {
		http.Error(w, "invalid AdmissionReview", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	resp := h.Review(ctx, review.Request)
	resp.UID = review.Request.UID
	out, _ := json.Marshal(admissionv1.AdmissionReview{TypeMeta: review.TypeMeta, Response: resp})
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(out)
}

// Review returns an allowed response, with a patch when the pod needs one.
func (h *Handler) Review(ctx context.Context, req *admissionv1.AdmissionRequest) *admissionv1.AdmissionResponse {
	allow := &admissionv1.AdmissionResponse{Allowed: true}
	start := time.Now()
	ops, reason, err := h.patch(ctx, req)
	log := []any{"namespace", req.Namespace, "pod", podName(req), "reason", reason, "latency", time.Since(start).Round(time.Millisecond)}
	if err != nil {
		klog.ErrorS(err, "admitting pod unchanged", log...)
		return allow
	}
	if len(ops) == 0 {
		klog.V(2).InfoS("no mutation", log...)
		return allow
	}
	b, err := json.Marshal(ops)
	if err != nil {
		klog.ErrorS(err, "marshalling patch", log...)
		return allow
	}
	pt := admissionv1.PatchTypeJSONPatch
	allow.Patch, allow.PatchType = b, &pt
	klog.InfoS("mutated", log...)
	return allow
}

func (h *Handler) patch(ctx context.Context, req *admissionv1.AdmissionRequest) ([]mutate.Op, string, error) {
	if h.Config.Mode == config.ModeOff {
		return nil, "mode off", nil
	}
	if req.Operation != admissionv1.Create || req.Kind.Kind != "Pod" || req.SubResource != "" {
		return nil, "not a pod create", nil
	}
	if h.Config.Excluded(req.Namespace) {
		return nil, "excluded namespace", nil
	}
	var pod corev1.Pod
	if err := json.Unmarshal(req.Object.Raw, &pod); err != nil {
		return nil, "decode", fmt.Errorf("decoding pod: %w", err)
	}
	if _, done := pod.Annotations[mutate.MutatedAnnotate]; done {
		return nil, "already mutated", nil
	}
	limit, pools := h.Config.LimitFor(&pod)
	if limit == 0 {
		return nil, fmt.Sprintf("unlimited (nodepools %v)", pools), nil
	}
	vols, err := h.Resolver.Resolve(ctx, req.Namespace, &pod)
	if err != nil {
		return nil, "resolve", err
	}
	if len(vols) == 0 {
		return nil, "no volumes of driver " + h.Config.DriverName, nil
	}
	if len(vols) > limit {
		return nil, fmt.Sprintf("%d volumes exceed limit %d", len(vols), limit), nil
	}
	switch h.Config.Mode {
	case config.ModeSpread:
		ops, _ := mutate.Spread(&pod, limit, len(vols))
		return ops, fmt.Sprintf("spread limit=%d volumes=%d", limit, len(vols)), nil
	case config.ModeSlots:
		dryRun := req.DryRun != nil && *req.DryRun
		got, err := h.Allocator.Assign(ctx, vols, limit, !dryRun)
		if errors.Is(err, slots.ErrCollision) || errors.Is(err, slots.ErrTooMany) {
			return nil, err.Error(), nil
		}
		if err != nil {
			return nil, "assign", err
		}
		ids := make([]string, len(vols))
		for i, v := range vols {
			ids[i] = v.ID
		}
		return mutate.Slots(&pod, ids, got, limit), fmt.Sprintf("slots limit=%d slots=%v ids=%v", limit, got, ids), nil
	}
	return nil, "unknown mode", nil
}

func podName(req *admissionv1.AdmissionRequest) string {
	if req.Name != "" {
		return req.Name
	}
	var m struct {
		Metadata struct {
			GenerateName string `json:"generateName"`
		} `json:"metadata"`
	}
	_ = json.Unmarshal(req.Object.Raw, &m)
	return m.Metadata.GenerateName + "*"
}
