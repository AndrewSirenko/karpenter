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

package scheduling

import (
	"context"
	"fmt"

	"github.com/awslabs/operatorpkg/serrors"
	"github.com/samber/lo"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	volumeutil "sigs.k8s.io/karpenter/pkg/utils/volume"
)

// NewStorageCapacityExceededError wraps the given error with structured details about the driver whose storage
// capacity would be exceeded.
func NewStorageCapacityExceededError(err error, driver string, requested, capacity resource.Quantity) error {
	return serrors.Wrap(err, "provisioner", driver, "requested-storage", requested.String(), "storage-capacity", capacity.String())
}

// StorageRequests is the storage requested from node-local CSI drivers, keyed by driver name and then by PVC so that
// a claim shared by several pods is only counted once.
type StorageRequests map[string]map[string]resource.Quantity

func (s StorageRequests) Add(driver, pvcID string, size resource.Quantity) {
	if _, ok := s[driver]; !ok {
		s[driver] = map[string]resource.Quantity{}
	}
	s[driver][pvcID] = size
}

// Insert adds the claims in other to s.
func (s StorageRequests) Insert(other StorageRequests) {
	for driver, claims := range other {
		for id, size := range claims {
			s.Add(driver, id, size)
		}
	}
}

// Union returns a copy of s with the claims in other added.
func (s StorageRequests) Union(other StorageRequests) StorageRequests {
	out := StorageRequests{}
	out.Insert(s)
	out.Insert(other)
	return out
}

// Total returns the storage requested from the driver.
func (s StorageRequests) Total(driver string) resource.Quantity {
	total := resource.Quantity{}
	for _, size := range s[driver] {
		total.Add(size)
	}
	return total
}

func (s StorageRequests) DeepCopy() StorageRequests {
	if s == nil {
		return nil
	}
	return StorageRequests{}.Union(s)
}

// ExceedsStorageCapacity returns an error if the requests exceed the capacity of any driver with a known capacity.
// Drivers without a known capacity are not constrained.
func ExceedsStorageCapacity(requests StorageRequests, capacity map[string]resource.Quantity) error {
	for driver := range requests {
		c, ok := capacity[driver]
		if !ok {
			continue
		}
		if total := requests.Total(driver); total.Cmp(c) > 0 {
			return NewStorageCapacityExceededError(fmt.Errorf("would exceed storage capacity"), driver, total, c)
		}
	}
	return nil
}

// GetStorageRequests returns the storage the pod requests from CSI drivers that publish storage capacity
// (CSIDriver spec.storageCapacity=true). Bound claims are sized by their PersistentVolume, unbound claims by their
// request. Generic ephemeral volumes are counted through the claim created for them.
func GetStorageRequests(ctx context.Context, kubeClient client.Client, pod *v1.Pod) (StorageRequests, error) {
	requests := StorageRequests{}
	for _, volume := range pod.Spec.Volumes {
		pvc, err := volumeutil.GetPersistentVolumeClaim(ctx, kubeClient, pod, volume)
		if pvc == nil && err == nil {
			continue
		}
		if err != nil {
			// GetVolumes logs claims that were deleted out from under the pod, so skip them silently here.
			if errors.IsNotFound(err) {
				continue
			}
			return nil, err
		}
		driver, err := ResolveDriver(ctx, kubeClient, pod, volume.Name, pvc, lo.FromPtr(pvc.Spec.StorageClassName))
		if err != nil {
			return nil, err
		}
		if driver == "" {
			continue
		}
		tracked, err := tracksStorageCapacity(ctx, kubeClient, driver)
		if err != nil {
			return nil, err
		}
		if !tracked {
			continue
		}
		size, err := claimSize(ctx, kubeClient, pvc)
		if err != nil {
			return nil, err
		}
		requests.Add(driver, client.ObjectKeyFromObject(pvc).String(), size)
	}
	return requests, nil
}

func tracksStorageCapacity(ctx context.Context, kubeClient client.Client, driver string) (bool, error) {
	var csiDriver storagev1.CSIDriver
	if err := kubeClient.Get(ctx, client.ObjectKey{Name: driver}, &csiDriver); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return lo.FromPtr(csiDriver.Spec.StorageCapacity), nil
}

func claimSize(ctx context.Context, kubeClient client.Client, pvc *v1.PersistentVolumeClaim) (resource.Quantity, error) {
	if pvc.Spec.VolumeName != "" {
		var pv v1.PersistentVolume
		if err := kubeClient.Get(ctx, client.ObjectKey{Name: pvc.Spec.VolumeName}, &pv); err != nil {
			if !errors.IsNotFound(err) {
				return resource.Quantity{}, err
			}
		} else if size, ok := pv.Spec.Capacity[v1.ResourceStorage]; ok {
			return size, nil
		}
	}
	return pvc.Spec.Resources.Requests[v1.ResourceStorage], nil
}
