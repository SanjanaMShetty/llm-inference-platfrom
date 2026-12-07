package controller

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"llm-platform/api/v1alpha1"
)

const (
	kedaAPIVersion = "keda.sh/v1alpha1"
	kedaGroup      = "keda.sh"
	kedaKind       = "ScaledObject"
	// The in-cluster default supports Prometheus installations without TLS.
	// TLS deployments set prometheusAddress and prometheusTriggerAuthentication.
	defaultPrometheusAddress   = "http://prometheus-operated.monitoring.svc:9090" //NOSONAR
	defaultQueueTarget         = int32(1)
	defaultKVCacheTarget       = 0.8
	defaultTTFTTargetSeconds   = 2.0
	defaultWeightLoadStabilize = int32(defaultWeightLoadSeconds)
	kedaNotInstalledMessage    = "KEDA ScaledObject CRD is not installed; the Deployment remains at minReplicas"
)

type autoscalingResult struct {
	condition metav1.Condition
	requeue   time.Duration
	err       error
}

// autoscalerForBackend reports whether the selected backend exports the metric
// contract consumed by the generated ScaledObject. Ollama is deliberately false:
// the project does not assume an Ollama metric API or translate unrelated metrics.
func autoscalerForBackend(backend v1alpha1.Backend) bool {
	profile, err := profileFor(backend)
	return err == nil && profile.metrics
}

func (r *InferenceServiceReconciler) reconcileAutoscaler(ctx context.Context, isvc *v1alpha1.InferenceService, dep *appsv1.Deployment) autoscalingResult {
	if !autoscalerForBackend(isvc.Spec.Backend) {
		return r.reconcileFixedReplicas(ctx, isvc, dep, "MetricsUnavailable", "backend does not expose the vLLM autoscaling metrics; replicas are set to minReplicas")
	}
	spec := autoscalingSpec(isvc)
	if spec.MaxReplicas <= spec.MinReplicas {
		return r.reconcileFixedReplicas(ctx, isvc, dep, "FixedReplicaCount", "minReplicas equals maxReplicas; the service is fixed at that replica count")
	}
	if err := r.scaledObjectMappingError(); err != nil {
		if isKEDAMissing(err) {
			r.resetRESTMapper()
			return autoscalingResult{condition: autoCondition(isvc, metav1.ConditionUnknown, "KEDANotInstalled", kedaNotInstalledMessage), requeue: 30 * time.Second}
		}
		return autoscalingResult{condition: autoCondition(isvc, metav1.ConditionUnknown, "KEDADiscoveryFailed", err.Error()), requeue: 30 * time.Second, err: err}
	}

	obj := buildScaledObject(isvc)
	if err := r.applyOwnedChild(ctx, isvc, obj); err != nil {
		if isKEDAMissing(err) {
			r.resetRESTMapper()
			return autoscalingResult{condition: autoCondition(isvc, metav1.ConditionUnknown, "KEDANotInstalled", kedaNotInstalledMessage), requeue: 30 * time.Second}
		}
		return autoscalingResult{condition: autoCondition(isvc, metav1.ConditionFalse, "KEDAApplyFailed", err.Error()), requeue: 15 * time.Second, err: err}
	}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: isvc.Namespace, Name: isvc.Name}, obj); err != nil {
		if isKEDAMissing(err) {
			r.resetRESTMapper()
			return autoscalingResult{condition: autoCondition(isvc, metav1.ConditionUnknown, "KEDANotInstalled", kedaNotInstalledMessage), requeue: 30 * time.Second}
		}
		return autoscalingResult{condition: autoCondition(isvc, metav1.ConditionUnknown, "KEDAReadFailed", err.Error()), requeue: 15 * time.Second, err: err}
	}

	condition := scaledObjectReadyCondition(obj)
	condition.ObservedGeneration = isvc.Generation
	return autoscalingResult{condition: condition, requeue: 15 * time.Second}
}

func (r *InferenceServiceReconciler) reconcileFixedReplicas(ctx context.Context, isvc *v1alpha1.InferenceService, dep *appsv1.Deployment, reason, message string) autoscalingResult {
	scaler, err := r.deleteScaledObject(ctx, isvc)
	if err != nil {
		return autoscalingResult{condition: autoCondition(isvc, metav1.ConditionFalse, "KEDACleanupFailed", err.Error()), err: err}
	}
	if scaler {
		return waitingForReplicaOwnership(isvc, "waiting for the owned KEDA ScaledObject to be removed")
	}
	if dep != nil {
		hpa, err := r.hasTargetingHPA(ctx, dep)
		if err != nil {
			return autoscalingResult{condition: autoCondition(isvc, metav1.ConditionUnknown, "HPADiscoveryFailed", err.Error()), err: err}
		}
		if hpa {
			return waitingForReplicaOwnership(isvc, "an HPA still targets the Deployment")
		}
		want := initialReplicas(isvc)
		if ptr.Deref(dep.Spec.Replicas, 1) != want {
			if err := r.bootstrapReplicas(ctx, dep, want); err != nil {
				return autoscalingResult{condition: autoCondition(isvc, metav1.ConditionFalse, "FixedReplicasApplyFailed", err.Error()), err: err}
			}
			dep.Spec.Replicas = &want
		}
	}
	return autoscalingResult{condition: autoCondition(isvc, metav1.ConditionFalse, reason, message)}
}

func (r *InferenceServiceReconciler) hasTargetingHPA(ctx context.Context, dep *appsv1.Deployment) (bool, error) {
	var list autoscalingv2.HorizontalPodAutoscalerList
	if err := r.liveReader().List(ctx, &list, client.InNamespace(dep.Namespace)); err != nil {
		return false, fmt.Errorf("list HorizontalPodAutoscalers: %w", err)
	}
	for _, hpa := range list.Items {
		ref := hpa.Spec.ScaleTargetRef
		if ref.Kind == "Deployment" && ref.Name == dep.Name {
			return true, nil
		}
	}
	return false, nil
}

func waitingForReplicaOwnership(isvc *v1alpha1.InferenceService, message string) autoscalingResult {
	return autoscalingResult{
		condition: autoCondition(isvc, metav1.ConditionUnknown, "WaitingForReplicaOwnership", message),
		requeue:   5 * time.Second,
	}
}

func (r *InferenceServiceReconciler) scaledObjectMappingError() error {
	if r.RESTMapper == nil {
		return nil
	}
	_, err := r.RESTMapper.RESTMapping(schema.GroupKind{Group: kedaGroup, Kind: kedaKind}, "v1alpha1")
	return err
}

func (r *InferenceServiceReconciler) resetRESTMapper() {
	if mapper, ok := r.RESTMapper.(interface{ Reset() }); ok {
		mapper.Reset()
	}
}

func autoscalingSpec(isvc *v1alpha1.InferenceService) v1alpha1.AutoscalingSpec {
	spec := v1alpha1.AutoscalingSpec{MinReplicas: 1, MaxReplicas: 1}
	if isvc.Spec.Autoscaling != nil {
		spec = *isvc.Spec.Autoscaling
	}
	if spec.MinReplicas < 1 {
		spec.MinReplicas = 1
	}
	if spec.MaxReplicas < spec.MinReplicas {
		spec.MaxReplicas = spec.MinReplicas
	}
	if spec.PrometheusAddress == "" {
		spec.PrometheusAddress = defaultPrometheusAddress
	}
	if spec.QueueTargetAverage < 1 {
		spec.QueueTargetAverage = defaultQueueTarget
	}
	if spec.KVCacheTarget <= 0 {
		spec.KVCacheTarget = defaultKVCacheTarget
	}
	if spec.TTFTTargetSeconds <= 0 {
		spec.TTFTTargetSeconds = defaultTTFTTargetSeconds
	}
	return spec
}

// buildScaledObject creates the KEDA resource without mentioning Deployment
// replicas. KEDA/HPA therefore becomes the only replica writer after bootstrap.
func buildScaledObject(isvc *v1alpha1.InferenceService) *unstructured.Unstructured {
	a := autoscalingSpec(isvc)
	weightLoadSeconds := isvc.Spec.WeightLoadTimeSeconds
	if weightLoadSeconds < 1 {
		weightLoadSeconds = defaultWeightLoadStabilize
	}
	if weightLoadSeconds > 3600 {
		weightLoadSeconds = 3600
	}
	selector := fmt.Sprintf("namespace=%q,llm_platform_io_inference_service=%q", isvc.Namespace, isvc.Name)
	queueQuery := fmt.Sprintf(`sum(vllm:num_requests_waiting{%s})`, selector)
	kvQuery := fmt.Sprintf(`max(vllm:kv_cache_usage_perc{%s})`, selector)
	// An idle histogram exists but its quantile is NaN. Suppress it before
	// the zero fallback so the TTFT trigger does not prevent idle scale-down.
	ttftQuery := fmt.Sprintf(`(histogram_quantile(0.95, sum by (le) (rate(vllm:time_to_first_token_seconds_bucket{%[1]s}[2m]))) and sum(rate(vllm:time_to_first_token_seconds_bucket{%[1]s,le="+Inf"}[2m])) > 0) or vector(0)`, selector)

	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": kedaAPIVersion,
		"kind":       kedaKind,
		"metadata": map[string]interface{}{
			"name":      isvc.Name,
			"namespace": isvc.Namespace,
			"labels": map[string]interface{}{
				labelManagedBy: managedByValue,
				labelInstance:  isvc.Name,
			},
			"ownerReferences": []interface{}{map[string]interface{}{
				"apiVersion":         v1alpha1.GroupVersion.String(),
				"kind":               "InferenceService",
				"name":               isvc.Name,
				"uid":                string(isvc.UID),
				"controller":         true,
				"blockOwnerDeletion": true,
			}},
		},
		"spec": map[string]interface{}{
			"scaleTargetRef": map[string]interface{}{
				"apiVersion": "apps/v1",
				"kind":       "Deployment",
				"name":       isvc.Name,
			},
			"pollingInterval": int64(5),
			"minReplicaCount": int64(a.MinReplicas),
			"maxReplicaCount": int64(a.MaxReplicas),
			"advanced": map[string]interface{}{
				"horizontalPodAutoscalerConfig": map[string]interface{}{
					"behavior": map[string]interface{}{
						"scaleUp": map[string]interface{}{
							"stabilizationWindowSeconds": int64(0),
							"selectPolicy":               "Max",
							"policies": []interface{}{
								map[string]interface{}{"type": "Pods", "value": int64(2), "periodSeconds": int64(15)},
								map[string]interface{}{"type": "Percent", "value": int64(100), "periodSeconds": int64(15)},
							},
						},
						"scaleDown": map[string]interface{}{
							"stabilizationWindowSeconds": int64(weightLoadSeconds),
							"selectPolicy":               "Min",
							"policies": []interface{}{
								map[string]interface{}{"type": "Pods", "value": int64(1), "periodSeconds": int64(60)},
							},
						},
					},
				},
			},
			"triggers": []interface{}{
				prometheusTrigger(a.PrometheusAddress, a.PrometheusTriggerAuthentication, queueQuery, strconv.FormatInt(int64(a.QueueTargetAverage), 10), "AverageValue"),
				prometheusTrigger(a.PrometheusAddress, a.PrometheusTriggerAuthentication, kvQuery, fmt.Sprintf("%g", a.KVCacheTarget), "Value"),
				prometheusTrigger(a.PrometheusAddress, a.PrometheusTriggerAuthentication, ttftQuery, fmt.Sprintf("%g", a.TTFTTargetSeconds), "Value"),
			},
		},
	}}
}

func prometheusTrigger(address, authenticationName, query, threshold, metricType string) map[string]interface{} {
	trigger := map[string]interface{}{
		"type":       "prometheus",
		"metricType": metricType,
		"metadata": map[string]interface{}{
			"serverAddress":    address,
			"query":            query,
			"threshold":        threshold,
			"ignoreNullValues": "false",
		},
	}
	if authenticationName != "" {
		// KEDA 2.21 only builds the Prometheus TLS transport from the
		// TriggerAuthentication parameters when tls auth mode is explicit.
		trigger["metadata"].(map[string]interface{})["authModes"] = "tls"
		trigger["authenticationRef"] = map[string]interface{}{"name": authenticationName}
	}
	return trigger
}

func (r *InferenceServiceReconciler) deleteScaledObject(ctx context.Context, isvc *v1alpha1.InferenceService) (bool, error) {
	if r.RESTMapper == nil {
		return false, nil
	}
	if err := r.scaledObjectMappingError(); err != nil {
		if isKEDAMissing(err) {
			return false, nil
		}
		return false, err
	}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: kedaGroup, Version: "v1alpha1", Kind: kedaKind})
	obj.SetName(isvc.Name)
	obj.SetNamespace(isvc.Namespace)
	pending, err := r.deleteOwnedChild(ctx, isvc, obj)
	if isKEDAMissing(err) {
		return false, nil
	}
	return pending, err
}

func isKEDAMissing(err error) bool {
	if err == nil {
		return false
	}
	return apiMeta.IsNoMatchError(err) || strings.Contains(err.Error(), `no matches for kind "ScaledObject"`)
}

func scaledObjectReadyCondition(obj *unstructured.Unstructured) metav1.Condition {
	conditions, found, err := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if err != nil || !found {
		return waitingForKEDACondition()
	}
	for _, raw := range conditions {
		condition, ok := raw.(map[string]interface{})
		if !ok || condition["type"] != "Ready" {
			continue
		}
		return kedaReadyCondition(condition)
	}
	return waitingForKEDACondition()
}

func kedaReadyCondition(condition map[string]interface{}) metav1.Condition {
	status, _, _ := unstructured.NestedString(condition, "status")
	reason, _, _ := unstructured.NestedString(condition, "reason")
	message, _, _ := unstructured.NestedString(condition, "message")
	statusValue := metav1.ConditionUnknown
	switch status {
	case "True":
		statusValue = metav1.ConditionTrue
	case "False":
		statusValue = metav1.ConditionFalse
	}
	if reason == "" {
		reason = "KEDAReported"
	}
	if message == "" {
		message = "KEDA has not provided a scaler health message"
	}
	return metav1.Condition{Type: v1alpha1.ConditionAutoscaling, Status: statusValue, Reason: sanitizeReason(reason), Message: truncate(message)}
}

func waitingForKEDACondition() metav1.Condition {
	return metav1.Condition{
		Type:    v1alpha1.ConditionAutoscaling,
		Status:  metav1.ConditionUnknown,
		Reason:  "WaitingForKEDA",
		Message: "ScaledObject was applied; waiting for KEDA to report its Ready condition",
	}
}

func autoCondition(isvc *v1alpha1.InferenceService, status metav1.ConditionStatus, reason, message string) metav1.Condition {
	return metav1.Condition{
		Type:               v1alpha1.ConditionAutoscaling,
		Status:             status,
		Reason:             sanitizeReason(reason),
		Message:            truncate(message),
		ObservedGeneration: isvc.Generation,
	}
}
