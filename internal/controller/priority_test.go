package controller

import (
	"context"
	"testing"

	discoveryv1 "k8s.io/api/discovery/v1"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"

	"llm-platform/api/v1alpha1"
)

func TestBuildInferencePoolUsesServicePodSelectorAndEPP(t *testing.T) {
	isvc := testISVC()
	pool := buildInferencePool(isvc, "llm-d-router-epp", 9002)
	if got := pool.GetAPIVersion(); got != "inference.networking.k8s.io/v1" {
		t.Fatalf("apiVersion = %q", got)
	}
	if got := pool.GetKind(); got != "InferencePool" {
		t.Fatalf("kind = %q", got)
	}
	selector, found, err := unstructured.NestedStringMap(pool.Object, "spec", "selector", "matchLabels")
	if err != nil || !found || selector[labelInstance] != isvc.Name {
		t.Fatalf("pool selector = %#v, found=%v, err=%v", selector, found, err)
	}
	ports, found, err := unstructured.NestedSlice(pool.Object, "spec", "targetPorts")
	if err != nil || !found || len(ports) != 1 {
		t.Fatalf("target ports = %#v, found=%v, err=%v", ports, found, err)
	}
	portMap := ports[0].(map[string]interface{})
	if portMap["number"] != int64(8000) {
		t.Fatalf("target port = %#v, want fake backend port 8000", portMap["number"])
	}
	eppPort, found, err := unstructured.NestedInt64(pool.Object, "spec", "endpointPickerRef", "port", "number")
	if err != nil || !found || eppPort != 9002 {
		t.Fatalf("EPP port = %d, found=%v, err=%v", eppPort, found, err)
	}
	epp, found, err := unstructured.NestedString(pool.Object, "spec", "endpointPickerRef", "name")
	if err != nil || !found || epp != "llm-d-router-epp" {
		t.Fatalf("EPP name = %q, found=%v, err=%v", epp, found, err)
	}
}

func TestBuildInferenceObjectiveUsesCurrentLLMDAPI(t *testing.T) {
	isvc := testISVC()
	isvc.Spec.Priority = ptr.To(int32(100))
	obj := buildInferenceObjective(isvc)
	if got := obj.GetAPIVersion(); got != "llm-d.ai/v1" {
		t.Fatalf("apiVersion = %q", got)
	}
	priority, found, err := unstructured.NestedInt64(obj.Object, "spec", "priority")
	if err != nil || !found || priority != 100 {
		t.Fatalf("priority = %d, found=%v, err=%v", priority, found, err)
	}
	pools, found, err := unstructured.NestedSlice(obj.Object, "spec", "poolRefs")
	if err != nil || !found || len(pools) != 1 || pools[0].(map[string]interface{})["name"] != isvc.Name {
		t.Fatalf("poolRefs = %#v, found=%v, err=%v", pools, found, err)
	}
}

func TestMissingInferenceExtensionReportsPriorityNotApplied(t *testing.T) {
	isvc := testISVC()
	isvc.Spec.Priority = ptr.To(int32(20))
	mapper := metaNoMatchMapper()
	reconciler := &InferenceServiceReconciler{RESTMapper: mapper}
	result := reconciler.reconcilePriority(context.Background(), isvc)
	if result.condition.Status != metav1.ConditionFalse || result.condition.Reason != "InferencePoolCRDMissing" {
		t.Fatalf("condition = %#v, want False/InferencePoolCRDMissing", result.condition)
	}
	if result.requeue == 0 || result.err != nil {
		t.Fatalf("missing optional API result = %#v, want periodic retry without error", result)
	}
}

func TestPriorityConditionRemovedWhenPriorityUnset(t *testing.T) {
	isvc := testISVC()
	isvc.Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.ConditionPriorityApplied, Status: metav1.ConditionFalse,
		Reason: "InferenceObjectiveCRDMissing", Message: "not installed",
	}}
	status := buildStatus(isvc.Status, isvc, observation{})
	for _, condition := range status.Conditions {
		if condition.Type == v1alpha1.ConditionPriorityApplied {
			t.Fatalf("priority condition remains for unset priority: %#v", condition)
		}
	}
}

func TestHasReadyEndpointSliceConditions(t *testing.T) {
	tests := []struct {
		name      string
		endpoints []discoveryv1.Endpoint
		want      bool
	}{
		{name: "ready", endpoints: []discoveryv1.Endpoint{{Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)}}}, want: true},
		{name: "unknown readiness is treated as ready", endpoints: []discoveryv1.Endpoint{{}}, want: true},
		{name: "not ready", endpoints: []discoveryv1.Endpoint{{Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(false)}}}, want: false},
		{name: "terminating endpoint is ignored", endpoints: []discoveryv1.Endpoint{{Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true), Terminating: ptr.To(true)}}}, want: false},
		{name: "empty slice", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			slices := []discoveryv1.EndpointSlice{{Endpoints: tt.endpoints}}
			if got := hasReadyEndpoint(slices); got != tt.want {
				t.Fatalf("hasReadyEndpoint() = %v, want %v", got, tt.want)
			}
		})
	}
}

func metaNoMatchMapper() apiMeta.RESTMapper {
	return apiMeta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: inferencePoolGroup, Version: "v1"}})
}
