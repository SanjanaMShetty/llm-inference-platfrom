package controller

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	v1alpha1 "llm-platform/api/v1alpha1"
)

func TestDRAClaimTemplateIncludesMemorySelector(t *testing.T) {
	isvc := testISVC()
	isvc.Spec.Accelerator = &v1alpha1.AcceleratorSpec{
		DeviceClassName: "gpu.example.com",
		MinimumMemory:   "24Gi",
	}

	claim, err := buildResourceClaimTemplate(isvc)
	if err != nil {
		t.Fatal(err)
	}
	if claim == nil {
		t.Fatal("expected a per-service ResourceClaimTemplate")
	}
	if claim.Name != versionedClaimTemplateName(isvc) || claim.Namespace != isvc.Namespace {
		t.Fatalf("claim identity = %s/%s, want %s/%s", claim.Namespace, claim.Name, isvc.Namespace, versionedClaimTemplateName(isvc))
	}
	requests := claim.Spec.Spec.Devices.Requests
	if len(requests) != 1 || requests[0].Name != "accelerator" || requests[0].Exactly == nil {
		t.Fatalf("unexpected DRA device requests: %#v", requests)
	}
	exact := requests[0].Exactly
	if exact.DeviceClassName != "gpu.example.com" || exact.Count != 1 {
		t.Fatalf("unexpected exact device request: %#v", exact)
	}
	if len(exact.Selectors) != 1 || exact.Selectors[0].CEL == nil {
		t.Fatalf("expected a CEL capacity selector, got %#v", exact.Selectors)
	}
	want := "device.capacity['gpu.example.com'].memory.compareTo(quantity(\"24Gi\")) >= 0"
	if exact.Selectors[0].CEL.Expression != want {
		t.Fatalf("selector = %q, want %q", exact.Selectors[0].CEL.Expression, want)
	}
}

func TestSharedDRAClaimSkipsTemplateAndUsesClaimReference(t *testing.T) {
	isvc := testISVC()
	isvc.Spec.Accelerator = &v1alpha1.AcceleratorSpec{SharedClaimName: "shared-gpu"}

	claim, err := buildResourceClaimTemplate(isvc)
	if err != nil {
		t.Fatal(err)
	}
	if claim != nil {
		t.Fatalf("shared claim must not create a template: %#v", claim)
	}
	deployment, err := buildDeployment(isvc)
	if err != nil {
		t.Fatal(err)
	}
	pod := deployment.Spec.Template.Spec
	if len(pod.ResourceClaims) != 1 || pod.ResourceClaims[0].ResourceClaimName == nil {
		t.Fatalf("expected a reference to the shared claim, got %#v", pod.ResourceClaims)
	}
	if *pod.ResourceClaims[0].ResourceClaimName != "shared-gpu" {
		t.Fatalf("shared claim name = %q, want shared-gpu", *pod.ResourceClaims[0].ResourceClaimName)
	}
	if len(pod.Tolerations) != 1 || pod.Tolerations[0].Key != "nvidia.com/gpu" ||
		pod.Tolerations[0].Value != "true" || pod.Tolerations[0].Effect != "NoSchedule" {
		t.Fatalf("GPU workload tolerations = %#v, want the NVIDIA GPU node-pool taint", pod.Tolerations)
	}
	if deployment.Spec.Strategy.Type != "Recreate" {
		t.Fatalf("device-holding rollout strategy = %q, want Recreate", deployment.Spec.Strategy.Type)
	}
}

func TestChangingDRARequestCreatesReplacementTemplate(t *testing.T) {
	requireEnvtest(t)
	ns := newNamespace(t)
	key := keyOf(ns, "dra-revision")
	isvc := createISVC(t, ns, key.Name, func(i *v1alpha1.InferenceService) {
		i.Spec.Accelerator = &v1alpha1.AcceleratorSpec{DeviceClassName: "gpu.example.com", MinimumMemory: "12Gi"}
	})
	legacy, err := buildResourceClaimTemplate(isvc)
	if err != nil {
		t.Fatal(err)
	}
	legacy.Name = isvc.Name
	if err := controllerutil.SetControllerReference(isvc, legacy, testScheme); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Create(bg(), legacy); err != nil {
		t.Fatal(err)
	}

	reconciler := newReconciler(k8sClient)
	reconcileOnce(t, reconciler, key)
	if claim := getDeployment(t, key).Spec.Template.Spec.ResourceClaims[0]; *claim.ResourceClaimTemplateName != legacy.Name {
		t.Fatalf("unchanged service references %q, want existing legacy template %q", *claim.ResourceClaimTemplateName, legacy.Name)
	}
	oldPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "old-pod", Namespace: ns, Labels: selectorLabels(isvc.Name)},
		Spec: corev1.PodSpec{
			Containers:     []corev1.Container{{Name: "test", Image: "test"}},
			ResourceClaims: []corev1.PodResourceClaim{{Name: "accelerator", ResourceClaimTemplateName: ptr.To(legacy.Name)}},
		},
	}
	if err := k8sClient.Create(bg(), oldPod); err != nil {
		t.Fatal(err)
	}

	updateISVC(t, key, func(i *v1alpha1.InferenceService) {
		i.Spec.Accelerator.MinimumMemory = "24Gi"
	})
	reconcileOnce(t, reconciler, key)
	replacement := *getDeployment(t, key).Spec.Template.Spec.ResourceClaims[0].ResourceClaimTemplateName
	if replacement == legacy.Name {
		t.Fatal("changed device request still references the immutable legacy template")
	}
	var template resourcev1.ResourceClaimTemplate
	if err := k8sClient.Get(bg(), keyOf(ns, replacement), &template); err != nil {
		t.Fatalf("get replacement template: %v", err)
	}
	if got := template.Spec.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression; got != "device.capacity['gpu.example.com'].memory.compareTo(quantity(\"24Gi\")) >= 0" {
		t.Fatalf("replacement selector = %q", got)
	}
	setDeploymentStatus(t, key, func(status *appsv1.DeploymentStatus) {
		status.Replicas, status.UpdatedReplicas = 1, 1
	})
	reconcileOnce(t, reconciler, key)
	if err := k8sClient.Get(bg(), keyOf(ns, legacy.Name), &template); err != nil {
		t.Fatalf("legacy template disappeared while old pod still references it: %v", err)
	}
	if err := k8sClient.Delete(bg(), oldPod, client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, reconciler, key)
	if err := k8sClient.Get(bg(), keyOf(ns, legacy.Name), &template); !apierrors.IsNotFound(err) {
		t.Fatalf("legacy template should be removed after the rollout, got %v", err)
	}
}
