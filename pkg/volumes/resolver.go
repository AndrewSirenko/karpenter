// Package volumes finds the PVs of one CSI driver that a pod uses.
package volumes

import (
	"context"
	"fmt"
	"sort"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
)

// Volume is one distinct volume of the target driver.
type Volume struct {
	// ID names the volume. It is the PV name when the PVC is bound, and
	// "pvc-<PVC UID>" when it is not, which is the name external-provisioner
	// gives the PV it creates.
	ID        string
	Namespace string
	PVCName   string
	// PVName is empty when the PVC is unbound.
	PVName string
}

type Resolver struct {
	Client kubernetes.Interface
	Driver string
}

// Resolve walks PVC -> PV -> spec.csi.driver for each PVC volume in the pod. An
// unbound PVC falls back to its StorageClass provisioner. Missing PVCs are
// logged and skipped. The result is deduplicated by ID and sorted.
func (r *Resolver) Resolve(ctx context.Context, namespace string, pod *corev1.Pod) ([]Volume, error) {
	seen := map[string]Volume{}
	for _, v := range pod.Spec.Volumes {
		if v.Ephemeral != nil {
			klog.V(2).InfoS("skipping generic ephemeral volume", "namespace", namespace, "volume", v.Name)
			continue
		}
		if v.PersistentVolumeClaim == nil {
			continue
		}
		claim := v.PersistentVolumeClaim.ClaimName
		pvc, err := r.Client.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, claim, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			klog.InfoS("PVC not found, skipping", "namespace", namespace, "pvc", claim)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("getting PVC %s/%s: %w", namespace, claim, err)
		}
		vol, ok, err := r.classify(ctx, pvc)
		if err != nil {
			return nil, err
		}
		if ok {
			seen[vol.ID] = vol
		}
	}
	out := make([]Volume, 0, len(seen))
	for _, v := range seen {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (r *Resolver) classify(ctx context.Context, pvc *corev1.PersistentVolumeClaim) (Volume, bool, error) {
	if pvc.Spec.VolumeName != "" {
		pv, err := r.Client.CoreV1().PersistentVolumes().Get(ctx, pvc.Spec.VolumeName, metav1.GetOptions{})
		switch {
		case err == nil:
			if pv.Spec.CSI == nil || pv.Spec.CSI.Driver != r.Driver {
				return Volume{}, false, nil
			}
			return Volume{ID: pv.Name, Namespace: pvc.Namespace, PVCName: pvc.Name, PVName: pv.Name}, true, nil
		case apierrors.IsNotFound(err):
			klog.InfoS("PV not found, falling back to StorageClass", "pvc", klog.KObj(pvc), "pv", pvc.Spec.VolumeName)
		default:
			return Volume{}, false, fmt.Errorf("getting PV %s: %w", pvc.Spec.VolumeName, err)
		}
	}
	sc := pvc.Spec.StorageClassName
	if sc == nil || *sc == "" {
		return Volume{}, false, nil
	}
	class, err := r.Client.StorageV1().StorageClasses().Get(ctx, *sc, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		klog.InfoS("StorageClass not found, skipping", "pvc", klog.KObj(pvc), "storageClass", *sc)
		return Volume{}, false, nil
	}
	if err != nil {
		return Volume{}, false, fmt.Errorf("getting StorageClass %s: %w", *sc, err)
	}
	if class.Provisioner != r.Driver {
		return Volume{}, false, nil
	}
	return Volume{ID: "pvc-" + string(pvc.UID), Namespace: pvc.Namespace, PVCName: pvc.Name}, true, nil
}
