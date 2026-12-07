package controller

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"llm-platform/api/v1alpha1"
)

func TestBuildScaledObjectUsesEarlySignalsAndPreservesReplicaOwnership(t *testing.T) {
	isvc := testISVC()
	isvc.UID = "service-uid"
	isvc.Spec.Autoscaling = &v1alpha1.AutoscalingSpec{
		MinReplicas: 2, MaxReplicas: 8, PrometheusAddress: "https://prometheus.monitoring.svc:9090",
		PrometheusTriggerAuthentication: "prometheus-ca",
		QueueTargetAverage:              1, KVCacheTarget: 0.75, TTFTTargetSeconds: 1.5,
	}
	isvc.Spec.WeightLoadTimeSeconds = 420

	obj := buildScaledObject(isvc)
	assertScaledObjectIdentityAndReplicas(t, obj, isvc)
	spec := nestedMap(t, obj.Object, "spec")
	triggers := nestedSlice(t, spec, "triggers")
	assertPrometheusTriggers(t, triggers)
	assertAutoscalingBehavior(t, spec)
}

func assertScaledObjectIdentityAndReplicas(t *testing.T, obj *unstructured.Unstructured, isvc *v1alpha1.InferenceService) {
	t.Helper()
	if obj.GetAPIVersion() != kedaAPIVersion || obj.GetKind() != kedaKind {
		t.Fatalf("GVK = %s %s", obj.GetAPIVersion(), obj.GetKind())
	}
	if len(obj.GetOwnerReferences()) != 1 || obj.GetOwnerReferences()[0].UID != isvc.UID {
		t.Fatalf("owner reference = %+v", obj.GetOwnerReferences())
	}
	spec := nestedMap(t, obj.Object, "spec")
	target := nestedMap(t, spec, "scaleTargetRef")
	if target["kind"] != "Deployment" || target["name"] != isvc.Name {
		t.Fatalf("scaleTargetRef = %v", target)
	}
	if _, found := spec["replicas"]; found {
		t.Fatal("ScaledObject must not write Deployment replica state directly")
	}
	if got, found, err := unstructured.NestedInt64(spec, "minReplicaCount"); err != nil || !found || got != 2 {
		t.Errorf("minReplicaCount = %d, want 2", got)
	}
	if got, found, err := unstructured.NestedInt64(spec, "maxReplicaCount"); err != nil || !found || got != 8 {
		t.Errorf("maxReplicaCount = %d, want 8", got)
	}
}

func assertPrometheusTriggers(t *testing.T, triggers []interface{}) {
	t.Helper()
	if len(triggers) != 3 {
		t.Fatalf("got %d triggers, want 3", len(triggers))
	}
	want := []struct {
		metricType string
		contains   string
	}{
		{"AverageValue", "vllm:num_requests_waiting"},
		{"Value", "vllm:kv_cache_usage_perc"},
		{"Value", "vllm:time_to_first_token_seconds_bucket"},
	}
	for i, trigger := range triggers {
		assertPrometheusTrigger(t, i, trigger, want[i].metricType, want[i].contains)
	}
	assertPrometheusTriggerThresholds(t, triggers)
}

func assertPrometheusTrigger(t *testing.T, index int, trigger interface{}, metricType, queryFragment string) {
	t.Helper()
	m, ok := trigger.(map[string]interface{})
	if !ok {
		t.Fatalf("trigger %d has type %T", index, trigger)
	}
	metadata, ok := m["metadata"].(map[string]interface{})
	if !ok {
		t.Fatalf("trigger %d metadata = %v", index, m["metadata"])
	}
	if m["metricType"] != metricType {
		t.Errorf("trigger %d metricType = %v, want %s", index, m["metricType"], metricType)
	}
	if query, _ := metadata["query"].(string); !containsString(query, queryFragment) {
		t.Errorf("trigger %d query = %q; missing %q", index, query, queryFragment)
	}
	if metadata["serverAddress"] != "https://prometheus.monitoring.svc:9090" {
		t.Errorf("trigger %d serverAddress = %v", index, metadata["serverAddress"])
	}
	if metadata["authModes"] != "tls" {
		t.Errorf("trigger %d authModes = %v, want tls", index, metadata["authModes"])
	}
	authentication, ok := m["authenticationRef"].(map[string]interface{})
	if !ok || authentication["name"] != "prometheus-ca" {
		t.Errorf("trigger %d authenticationRef = %v, want prometheus-ca", index, m["authenticationRef"])
	}
}

func assertPrometheusTriggerThresholds(t *testing.T, triggers []interface{}) {
	t.Helper()
	queue := triggers[0].(map[string]interface{})["metadata"].(map[string]interface{})
	if queue["threshold"] != "1" {
		t.Errorf("queue threshold = %v, want 1 request per replica", queue["threshold"])
	}
	ttft := triggers[2].(map[string]interface{})["metadata"].(map[string]interface{})
	if ttft["threshold"] != "1.5" {
		t.Errorf("TTFT threshold = %v, want 1.5 seconds", ttft["threshold"])
	}
}

func assertAutoscalingBehavior(t *testing.T, spec map[string]interface{}) {
	t.Helper()
	advanced := nestedMap(t, spec, "advanced")
	hpa := nestedMap(t, advanced, "horizontalPodAutoscalerConfig")
	behavior := nestedMap(t, hpa, "behavior")
	scaleDown := nestedMap(t, behavior, "scaleDown")
	if got, found, err := unstructured.NestedInt64(scaleDown, "stabilizationWindowSeconds"); err != nil || !found || got != 420 {
		t.Errorf("scale-down stabilization = %d seconds, want declared weight-load time 420", got)
	}
	scaleUp := nestedMap(t, behavior, "scaleUp")
	if got, found, err := unstructured.NestedInt64(scaleUp, "stabilizationWindowSeconds"); err != nil || !found || got != 0 {
		t.Errorf("scale-up stabilization = %d, want immediate scale-up", got)
	}
	policies, found, err := unstructured.NestedSlice(scaleUp, "policies")
	if err != nil || !found || len(policies) != 2 {
		t.Fatalf("scale-up policies = %v, err=%v", policies, err)
	}
}

func TestBuildScaledObjectFallsBackToDefaultWeightLoadWindow(t *testing.T) {
	isvc := testISVC()
	isvc.Spec.Autoscaling = &v1alpha1.AutoscalingSpec{MinReplicas: 1, MaxReplicas: 3}
	isvc.Spec.WeightLoadTimeSeconds = 0
	obj := buildScaledObject(isvc)
	window, found, err := unstructured.NestedInt64(obj.Object, "spec", "advanced", "horizontalPodAutoscalerConfig", "behavior", "scaleDown", "stabilizationWindowSeconds")
	if err != nil || !found || window != int64(defaultWeightLoadSeconds) {
		t.Fatalf("default stabilization = %d, found=%v, err=%v", window, found, err)
	}
}

func TestAutoscalingMetricSupportIsExplicitPerBackend(t *testing.T) {
	if !autoscalerForBackend(v1alpha1.BackendFake) || !autoscalerForBackend(v1alpha1.BackendVLLM) {
		t.Fatal("fake and vLLM must implement the documented metric contract")
	}
	if autoscalerForBackend(v1alpha1.BackendOllama) {
		t.Fatal("Ollama metrics are not part of the verified autoscaling contract")
	}
}

func TestAutoscalerMissingKEDAIsGraceful(t *testing.T) {
	client := fake.NewClientBuilder().WithScheme(testScheme).Build()
	isvc := testISVC()
	isvc.UID = "test-uid"
	isvc.Spec.Autoscaling = &v1alpha1.AutoscalingSpec{MinReplicas: 1, MaxReplicas: 4}
	r := &InferenceServiceReconciler{Client: client, Scheme: testScheme, RESTMapper: meta.NewDefaultRESTMapper([]schema.GroupVersion{})}
	got := r.reconcileAutoscaler(context.Background(), isvc, nil)
	if got.err != nil || got.condition.Status != metav1.ConditionUnknown || got.condition.Reason != "KEDANotInstalled" || got.requeue == 0 {
		t.Fatalf("result = %+v, want Unknown/KEDANotInstalled and retry without an error", got)
	}
}

func TestBackendWithoutMetricsDoesNotCreateScaler(t *testing.T) {
	client := fake.NewClientBuilder().WithScheme(testScheme).Build()
	isvc := testISVC()
	isvc.UID = "test-uid"
	isvc.Spec.Backend = v1alpha1.BackendOllama
	isvc.Spec.Autoscaling = &v1alpha1.AutoscalingSpec{MinReplicas: 2, MaxReplicas: 4}
	r := &InferenceServiceReconciler{Client: client, Scheme: testScheme}
	got := r.reconcileAutoscaler(context.Background(), isvc, nil)
	if got.err != nil || got.condition.Status != metav1.ConditionFalse || got.condition.Reason != "MetricsUnavailable" {
		t.Fatalf("result = %+v, want False/MetricsUnavailable without a reconcile error", got)
	}
}

func TestScaledObjectReadyCondition(t *testing.T) {
	obj := buildScaledObject(testISVC())
	obj.Object["status"] = map[string]interface{}{"conditions": []interface{}{
		map[string]interface{}{"type": "Ready", "status": "False", "reason": "TriggerError", "message": "no metric series"},
	}}
	got := scaledObjectReadyCondition(obj)
	if got.Type != v1alpha1.ConditionAutoscaling || got.Status != metav1.ConditionFalse || got.Reason != "TriggerError" || got.Message != "no metric series" {
		t.Fatalf("condition = %+v", got)
	}
}

func nestedMap(t *testing.T, object map[string]interface{}, fields ...string) map[string]interface{} {
	t.Helper()
	value, found, err := unstructured.NestedMap(object, fields...)
	if err != nil || !found {
		t.Fatalf("missing nested map %v (found=%v, err=%v)", fields, found, err)
	}
	return value
}

func nestedSlice(t *testing.T, object map[string]interface{}, fields ...string) []interface{} {
	t.Helper()
	value, found, err := unstructured.NestedSlice(object, fields...)
	if err != nil || !found {
		t.Fatalf("missing nested slice %v (found=%v, err=%v)", fields, found, err)
	}
	return value
}

func containsString(value, part string) bool {
	for i := 0; i+len(part) <= len(value); i++ {
		if value[i:i+len(part)] == part {
			return true
		}
	}
	return false
}
