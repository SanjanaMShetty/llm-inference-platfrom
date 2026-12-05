package controller

import (
	"testing"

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
	if claim.Name != isvc.Name || claim.Namespace != isvc.Namespace {
		t.Fatalf("claim identity = %s/%s, want %s/%s", claim.Namespace, claim.Name, isvc.Namespace, isvc.Name)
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
	if deployment.Spec.Strategy.Type != "Recreate" {
		t.Fatalf("device-holding rollout strategy = %q, want Recreate", deployment.Spec.Strategy.Type)
	}
}
