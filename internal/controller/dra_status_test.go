package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestAllocatedDevicesReportsSchedulerAssignment(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := resourcev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	claimName := "demo-claim-abc"
	claim := &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: claimName, Namespace: "test"},
		Status: resourcev1.ResourceClaimStatus{
			Allocation: &resourcev1.AllocationResult{
				Devices: resourcev1.DeviceAllocationResult{
					Results: []resourcev1.DeviceRequestAllocationResult{{
						Request: "accelerator",
						Driver:  "gpu.example.com",
						Pool:    "worker-a",
						Device:  "gpu-0",
					}},
				},
			},
		},
	}
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-pod", Namespace: "test"},
		Spec:       corev1.PodSpec{NodeName: "worker-a"},
		Status: corev1.PodStatus{ResourceClaimStatuses: []corev1.PodResourceClaimStatus{{
			Name:              "accelerator",
			ResourceClaimName: &claimName,
		}}},
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(claim).Build()
	reconciler := &InferenceServiceReconciler{Client: kubeClient}

	got, err := reconciler.allocatedDevices(context.Background(), []corev1.Pod{pod})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("allocated device count = %d, want 1", len(got))
	}
	device := got[0]
	if device.PodName != pod.Name || device.ClaimName != claimName || device.Driver != "gpu.example.com" || device.Pool != "worker-a" || device.Device != "gpu-0" || device.Node != "worker-a" {
		t.Fatalf("unexpected allocated device status: %#v", device)
	}

	shared := pod.DeepCopy()
	shared.Name = "shared-claim-pod"
	shared.Status.ResourceClaimStatuses = nil
	shared.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "accelerator", ResourceClaimName: &claimName}}
	got, err = reconciler.allocatedDevices(context.Background(), []corev1.Pod{*shared})
	if err != nil || len(got) != 1 || got[0].PodName != shared.Name || got[0].ClaimName != claimName || got[0].Device != device.Device {
		t.Fatalf("expected directly referenced shared device, got %v and error %v", got, err)
	}
	shared.Spec.NodeName = ""
	got, err = reconciler.allocatedDevices(context.Background(), []corev1.Pod{*shared})
	if err != nil || len(got) != 0 {
		t.Fatalf("unscheduled pod should not inherit another pod's shared result, got %v and error %v", got, err)
	}
}

func TestUnmatchedDRADeviceSurfacesSchedulerReason(t *testing.T) {
	pod := corev1.Pod{Status: corev1.PodStatus{
		Phase: corev1.PodPending,
		Conditions: []corev1.PodCondition{{
			Type:    corev1.PodScheduled,
			Status:  corev1.ConditionFalse,
			Reason:  corev1.PodReasonUnschedulable,
			Message: "no devices satisfy the requested memory capacity",
		}},
	}}

	unschedulable, failing := scanPods([]corev1.Pod{pod})
	if len(unschedulable) != 1 || len(failing) != 0 {
		t.Fatalf("scheduler classification: unschedulable=%v failing=%v", unschedulable, failing)
	}
	if unschedulable[0].Reason != "Unschedulable" || unschedulable[0].Message != "no devices satisfy the requested memory capacity" {
		t.Fatalf("scheduler reason was not preserved: %#v", unschedulable[0])
	}
}
