// Package slots gives each distinct volume a stable slot index and persists it
// as an annotation on the PV, or on the PVC while it is unbound.
package slots

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	"csi-volume-slots-webhook/pkg/volumes"
)

const Annotation = "csi.volume-slots/slot"

var (
	// ErrCollision means two of the pod's volumes already hold the same slot
	// modulo the pod's limit, so the pod can't be expressed with slot labels.
	ErrCollision = errors.New("volumes of the pod already share a slot")
	// ErrTooMany means the pod uses more distinct volumes than the limit.
	ErrTooMany = errors.New("pod uses more distinct volumes than the limit")
)

type Allocator struct {
	Client kubernetes.Interface
	// Size is the number of slot indexes tracked, the largest configured limit.
	Size int

	mu       sync.Mutex
	assigned map[string]int // volume ID -> slot, as last seen or written
	cursor   int
}

func NewAllocator(c kubernetes.Interface, size int) *Allocator {
	return &Allocator{Client: c, Size: size, assigned: map[string]int{}}
}

// Resync rebuilds the usage counts from the annotations stored in the cluster.
func (a *Allocator) Resync(ctx context.Context) error {
	m := map[string]int{}
	pvs, err := a.Client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("listing PVs: %w", err)
	}
	for _, pv := range pvs.Items {
		if s, ok := parse(pv.Annotations); ok {
			m[pv.Name] = s
		}
	}
	pvcs, err := a.Client.CoreV1().PersistentVolumeClaims("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("listing PVCs: %w", err)
	}
	for _, pvc := range pvcs.Items {
		s, ok := parse(pvc.Annotations)
		if !ok {
			continue
		}
		id := pvc.Spec.VolumeName
		if id == "" {
			id = "pvc-" + string(pvc.UID)
		}
		if _, dup := m[id]; !dup {
			m[id] = s
		}
	}
	a.mu.Lock()
	a.assigned = m
	a.mu.Unlock()
	return nil
}

func (a *Allocator) counts(limit int) []int {
	c := make([]int, limit)
	for _, s := range a.assigned {
		if s < a.Size {
			c[s%limit]++
		}
	}
	return c
}

// Assign returns one slot in [0, limit) per volume, all different. Slots that are
// already stored are kept. New volumes take the least-used free slot, ties going
// round-robin. With persist false (dry-run) nothing is written.
func (a *Allocator) Assign(ctx context.Context, vols []volumes.Volume, limit int, persist bool) ([]int, error) {
	if len(vols) > limit {
		return nil, ErrTooMany
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	out := make([]int, len(vols))
	taken := map[int]bool{}
	var fresh []int
	for i, v := range vols {
		s, ok, err := a.stored(ctx, v)
		if err != nil {
			return nil, err
		}
		if !ok {
			fresh = append(fresh, i)
			continue
		}
		a.assigned[v.ID] = s
		if taken[s%limit] {
			return nil, ErrCollision
		}
		taken[s%limit] = true
		out[i] = s % limit
	}
	for _, i := range fresh {
		s := a.pick(limit, taken)
		if persist {
			got, err := a.persist(ctx, vols[i], s)
			if err != nil {
				return nil, err
			}
			if got != s && taken[got%limit] {
				return nil, ErrCollision
			}
			s = got
		}
		a.assigned[vols[i].ID] = s
		taken[s%limit] = true
		out[i] = s % limit
	}
	return out, nil
}

func (a *Allocator) pick(limit int, taken map[int]bool) int {
	c := a.counts(limit)
	best := -1
	for k := 0; k < limit; k++ {
		s := (a.cursor + k) % limit
		if taken[s] {
			continue
		}
		if best == -1 || c[s] < c[best] {
			best = s
		}
	}
	a.cursor = (best + 1) % limit
	return best
}

// stored reads the slot from the PV, then from the PVC (set while it was unbound).
func (a *Allocator) stored(ctx context.Context, v volumes.Volume) (int, bool, error) {
	if v.PVName != "" {
		pv, err := a.Client.CoreV1().PersistentVolumes().Get(ctx, v.PVName, metav1.GetOptions{})
		if err != nil {
			return 0, false, fmt.Errorf("getting PV %s: %w", v.PVName, err)
		}
		if s, ok := parse(pv.Annotations); ok {
			return s, true, nil
		}
	}
	pvc, err := a.Client.CoreV1().PersistentVolumeClaims(v.Namespace).Get(ctx, v.PVCName, metav1.GetOptions{})
	if err != nil {
		return 0, false, fmt.Errorf("getting PVC %s/%s: %w", v.Namespace, v.PVCName, err)
	}
	s, ok := parse(pvc.Annotations)
	return s, ok, nil
}

// persist writes the slot with a resourceVersion precondition. If another writer
// got there first, its slot wins and is returned.
func (a *Allocator) persist(ctx context.Context, v volumes.Volume, slot int) (int, error) {
	for attempt := 0; attempt < 3; attempt++ {
		rv, existing, ok, err := a.read(ctx, v)
		if err != nil {
			return 0, err
		}
		if ok {
			return existing, nil
		}
		patch, _ := json.Marshal(map[string]any{"metadata": map[string]any{
			"resourceVersion": rv,
			"annotations":     map[string]string{Annotation: strconv.Itoa(slot)},
		}})
		if v.PVName != "" {
			_, err = a.Client.CoreV1().PersistentVolumes().Patch(ctx, v.PVName, types.MergePatchType, patch, metav1.PatchOptions{})
		} else {
			_, err = a.Client.CoreV1().PersistentVolumeClaims(v.Namespace).Patch(ctx, v.PVCName, types.MergePatchType, patch, metav1.PatchOptions{})
		}
		if apierrors.IsConflict(err) {
			klog.V(2).InfoS("slot write conflict, retrying", "volume", v.ID)
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("writing slot for %s: %w", v.ID, err)
		}
		return slot, nil
	}
	return 0, fmt.Errorf("writing slot for %s: too many conflicts", v.ID)
}

func (a *Allocator) read(ctx context.Context, v volumes.Volume) (string, int, bool, error) {
	var meta metav1.ObjectMeta
	if v.PVName != "" {
		pv, err := a.Client.CoreV1().PersistentVolumes().Get(ctx, v.PVName, metav1.GetOptions{})
		if err != nil {
			return "", 0, false, err
		}
		meta = pv.ObjectMeta
	} else {
		pvc, err := a.Client.CoreV1().PersistentVolumeClaims(v.Namespace).Get(ctx, v.PVCName, metav1.GetOptions{})
		if err != nil {
			return "", 0, false, err
		}
		meta = pvc.ObjectMeta
	}
	s, ok := parse(meta.Annotations)
	return meta.ResourceVersion, s, ok, nil
}

func parse(ann map[string]string) (int, bool) {
	v, ok := ann[Annotation]
	if !ok {
		return 0, false
	}
	s, err := strconv.Atoi(v)
	if err != nil || s < 0 {
		return 0, false
	}
	return s, true
}
