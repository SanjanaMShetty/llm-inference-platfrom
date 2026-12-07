package controller

import (
	"context"
	"sort"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	v1alpha1 "llm-platform/api/v1alpha1"
)

// allocatedDevices reads the scheduler's claim result for each pod and projects
// the assigned device identity into the InferenceService status.
func (r *InferenceServiceReconciler) allocatedDevices(ctx context.Context, pods []corev1.Pod) ([]v1alpha1.AllocatedDevice, error) {
	devices := make([]v1alpha1.AllocatedDevice, 0)
	for i := range pods {
		pod := &pods[i]
		if pod.DeletionTimestamp != nil || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		for name := range podClaimNames(pod) {
			claim := &resourcev1.ResourceClaim{}
			key := types.NamespacedName{Namespace: pod.Namespace, Name: name}
			if err := r.Get(ctx, key, claim); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return nil, err
			}
			allocated := false
			if claim.Status.Allocation != nil {
				for _, result := range claim.Status.Allocation.Devices.Results {
					devices = append(devices, v1alpha1.AllocatedDevice{
						PodName:   pod.Name,
						ClaimName: claim.Name,
						Driver:    result.Driver,
						Pool:      result.Pool,
						Device:    result.Device,
						Node:      pod.Spec.NodeName,
					})
					allocated = true
				}
			}
			// Keep compatibility with clusters that publish the older driver-reported status.
			if !allocated {
				for _, result := range claim.Status.Devices {
					devices = append(devices, v1alpha1.AllocatedDevice{
						PodName:   pod.Name,
						ClaimName: claim.Name,
						Driver:    result.Driver,
						Pool:      result.Pool,
						Device:    result.Device,
						Node:      pod.Spec.NodeName,
					})
				}
			}
		}
	}
	sort.Slice(devices, func(i, j int) bool {
		if devices[i].PodName != devices[j].PodName {
			return devices[i].PodName < devices[j].PodName
		}
		if devices[i].Driver != devices[j].Driver {
			return devices[i].Driver < devices[j].Driver
		}
		if devices[i].Pool != devices[j].Pool {
			return devices[i].Pool < devices[j].Pool
		}
		return devices[i].Device < devices[j].Device
	})
	return devices, nil
}

func podClaimNames(pod *corev1.Pod) map[string]struct{} {
	names := make(map[string]struct{})
	for _, status := range pod.Status.ResourceClaimStatuses {
		if status.ResourceClaimName != nil && *status.ResourceClaimName != "" {
			names[*status.ResourceClaimName] = struct{}{}
		}
	}
	// A shared claim can already be allocated to another pod. Only report it
	// for this pod once the scheduler has placed this pod on a node.
	if pod.Spec.NodeName != "" {
		for _, claim := range pod.Spec.ResourceClaims {
			if claim.ResourceClaimName != nil && *claim.ResourceClaimName != "" {
				names[*claim.ResourceClaimName] = struct{}{}
			}
		}
	}
	return names
}
