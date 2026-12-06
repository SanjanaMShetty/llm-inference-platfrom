package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"llm-platform/api/v1alpha1"
)

const (
	inferencePoolGroup = "inference.networking.k8s.io"
	objectiveGroup     = "llm-d.ai"
	flowControlAPIVer  = "v1"
	defaultEPPService  = "llm-d-router-epp"
	defaultEPPPort     = int32(9002)
)

type priorityResult struct {
	condition metav1.Condition
	requeue   time.Duration
	err       error
}

// reconcilePriority creates the per-service pool and optional objective. The
// Inference Extension and llm-d APIs are optional, so a missing CRD is reported
// in status and never blocks the base inference service.
func (r *InferenceServiceReconciler) reconcilePriority(ctx context.Context, isvc *v1alpha1.InferenceService) priorityResult {
	poolGVK := schema.GroupVersionKind{Group: inferencePoolGroup, Version: "v1", Kind: "InferencePool"}
	if err := r.apiMappingError(poolGVK); err != nil {
		if apiMeta.IsNoMatchError(err) {
			r.resetRESTMapper()
			return priorityResult{condition: missingPriorityCondition(isvc, "InferencePoolCRDMissing", "Gateway API Inference Extension InferencePool CRD is not installed; service priority is stored in spec but no router pool can read it"), requeue: 30 * time.Second}
		}
		return priorityResult{condition: priorityCondition(isvc, metav1.ConditionUnknown, "InferencePoolDiscoveryFailed", err.Error()), requeue: 30 * time.Second, err: err}
	}

	pool := buildInferencePool(isvc, r.eppServiceName(), r.eppPort())
	if err := r.applyPriorityObject(ctx, isvc, pool); err != nil {
		if apiMeta.IsNoMatchError(err) || apierrors.IsNotFound(err) && isMissingCRD(err) {
			r.resetRESTMapper()
			return priorityResult{condition: missingPriorityCondition(isvc, "InferencePoolCRDMissing", "InferencePool CRD is not installed; service priority remains in spec and is not applied"), requeue: 30 * time.Second}
		}
		return priorityResult{condition: priorityCondition(isvc, metav1.ConditionFalse, "InferencePoolApplyFailed", err.Error()), requeue: 15 * time.Second, err: err}
	}

	objectiveGVK := schema.GroupVersionKind{Group: objectiveGroup, Version: flowControlAPIVer, Kind: "InferenceObjective"}
	if isvc.Spec.Priority == nil {
		if err := r.apiMappingError(objectiveGVK); err != nil {
			if apiMeta.IsNoMatchError(err) {
				r.resetRESTMapper()
				return priorityResult{requeue: 30 * time.Second}
			}
			return priorityResult{requeue: 30 * time.Second, err: err}
		}
		if err := r.deletePriorityObject(ctx, isvc, objectiveGVK); err != nil {
			return priorityResult{requeue: 15 * time.Second, err: err}
		}
		return priorityResult{}
	}

	if err := r.apiMappingError(objectiveGVK); err != nil {
		if apiMeta.IsNoMatchError(err) {
			r.resetRESTMapper()
			return priorityResult{condition: missingPriorityCondition(isvc, "InferenceObjectiveCRDMissing", "priority is stored in spec but llm-d.ai/v1 InferenceObjective CRD is not installed; no endpoint picker can read it"), requeue: 30 * time.Second}
		}
		return priorityResult{condition: priorityCondition(isvc, metav1.ConditionUnknown, "ObjectiveDiscoveryFailed", err.Error()), requeue: 30 * time.Second, err: err}
	}

	objective := buildInferenceObjective(isvc)
	if err := r.applyPriorityObject(ctx, isvc, objective); err != nil {
		if apiMeta.IsNoMatchError(err) {
			r.resetRESTMapper()
			return priorityResult{condition: missingPriorityCondition(isvc, "InferenceObjectiveCRDMissing", "priority is stored in spec but the InferenceObjective API is unavailable"), requeue: 30 * time.Second}
		}
		return priorityResult{condition: priorityCondition(isvc, metav1.ConditionFalse, "InferenceObjectiveApplyFailed", err.Error()), requeue: 15 * time.Second, err: err}
	}
	stored := &unstructured.Unstructured{}
	stored.SetGroupVersionKind(objectiveGVK)
	if err := r.Get(ctx, client.ObjectKey{Namespace: isvc.Namespace, Name: isvc.Name}, stored); err != nil {
		return priorityResult{condition: priorityCondition(isvc, metav1.ConditionUnknown, "InferenceObjectiveReadFailed", err.Error()), requeue: 15 * time.Second, err: err}
	}
	storedPriority, found, err := unstructured.NestedInt64(stored.Object, "spec", "priority")
	if err != nil || !found || storedPriority != int64(*isvc.Spec.Priority) {
		return priorityResult{condition: priorityCondition(isvc, metav1.ConditionFalse, "InferenceObjectiveMismatch", "the stored InferenceObjective priority does not match spec.priority"), requeue: 15 * time.Second}
	}

	// A stored objective alone does not prove the router is deployed. Check the
	// same-namespace EPP Service and its ready endpoints before reporting applied.
	epp := &corev1.Service{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: isvc.Namespace, Name: r.eppServiceName()}, epp); err != nil {
		if apierrors.IsNotFound(err) {
			return priorityResult{condition: priorityCondition(isvc, metav1.ConditionFalse, "EndpointPickerMissing", fmt.Sprintf("priority objective is stored, but endpoint picker Service %q is missing in namespace %q", r.eppServiceName(), isvc.Namespace)), requeue: 30 * time.Second}
		}
		return priorityResult{condition: priorityCondition(isvc, metav1.ConditionUnknown, "EndpointPickerReadFailed", err.Error()), requeue: 15 * time.Second, err: err}
	}
	endpointSlices := &discoveryv1.EndpointSliceList{}
	if err := r.List(ctx, endpointSlices, client.InNamespace(isvc.Namespace), client.MatchingLabels{discoveryv1.LabelServiceName: epp.Name}); err != nil {
		return priorityResult{condition: priorityCondition(isvc, metav1.ConditionUnknown, "EndpointPickerEndpointSlicesReadFailed", err.Error()), requeue: 15 * time.Second, err: err}
	}
	if !hasReadyEndpoint(endpointSlices.Items) {
		return priorityResult{condition: priorityCondition(isvc, metav1.ConditionFalse, "EndpointPickerNotReady", "priority objective is stored, but the endpoint picker has no ready endpoints"), requeue: 15 * time.Second}
	}
	return priorityResult{condition: priorityCondition(isvc, metav1.ConditionTrue, "PriorityApplied", fmt.Sprintf("priority %d is stored in an InferenceObjective and endpoint picker %q has ready endpoints; its flowControl feature gate must be enabled", *isvc.Spec.Priority, epp.Name)), requeue: 30 * time.Second}
}

func (r *InferenceServiceReconciler) apiMappingError(gvk schema.GroupVersionKind) error {
	if r.RESTMapper == nil {
		return nil
	}
	_, err := r.RESTMapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	return err
}

func (r *InferenceServiceReconciler) eppServiceName() string {
	if r.EndpointPickerService != "" {
		return r.EndpointPickerService
	}
	return defaultEPPService
}

func (r *InferenceServiceReconciler) eppPort() int32 {
	if r.EndpointPickerPort > 0 {
		return r.EndpointPickerPort
	}
	return defaultEPPPort
}

func (r *InferenceServiceReconciler) applyPriorityObject(ctx context.Context, isvc *v1alpha1.InferenceService, object *unstructured.Unstructured) error {
	if err := controllerutil.SetControllerReference(isvc, object, r.Scheme); err != nil {
		return fmt.Errorf("set owner on %s: %w", object.GetKind(), err)
	}
	patch, err := serverSideApplyPatch(object)
	if err != nil {
		return fmt.Errorf("marshal %s apply patch: %w", object.GetKind(), err)
	}
	if err := r.Patch(ctx, object, patch, client.FieldOwner(fieldOwner), client.ForceOwnership); err != nil {
		return fmt.Errorf("apply %s: %w", object.GetKind(), err)
	}
	return nil
}

func (r *InferenceServiceReconciler) deletePriorityObject(ctx context.Context, isvc *v1alpha1.InferenceService, gvk schema.GroupVersionKind) error {
	object := &unstructured.Unstructured{}
	object.SetGroupVersionKind(gvk)
	object.SetName(isvc.Name)
	object.SetNamespace(isvc.Namespace)
	if err := r.Delete(ctx, object); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("delete obsolete %s: %w", gvk.Kind, err)
	}
	return nil
}

func buildInferencePool(isvc *v1alpha1.InferenceService, eppService string, eppPort int32) *unstructured.Unstructured {
	profile, _ := profileFor(isvc.Spec.Backend)
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": inferencePoolGroup + "/v1",
		"kind":       "InferencePool",
		"metadata": map[string]interface{}{
			"name": isvc.Name, "namespace": isvc.Namespace, "labels": map[string]interface{}{
				labelManagedBy: managedByValue, labelInstance: isvc.Name,
			},
		},
		"spec": map[string]interface{}{
			"selector":    map[string]interface{}{"matchLabels": map[string]interface{}{labelInstance: isvc.Name}},
			"targetPorts": []interface{}{map[string]interface{}{"number": int64(profile.port)}},
			"endpointPickerRef": map[string]interface{}{
				"kind": "Service", "name": eppService, "port": map[string]interface{}{"number": int64(eppPort)}, "failureMode": "FailClose",
			},
		},
	}}
}

func buildInferenceObjective(isvc *v1alpha1.InferenceService) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": objectiveGroup + "/" + flowControlAPIVer,
		"kind":       "InferenceObjective",
		"metadata": map[string]interface{}{
			"name": isvc.Name, "namespace": isvc.Namespace, "labels": map[string]interface{}{
				labelManagedBy: managedByValue, labelInstance: isvc.Name,
			},
		},
		"spec": map[string]interface{}{
			"priority": int64(*isvc.Spec.Priority),
			"poolRefs": []interface{}{map[string]interface{}{"name": isvc.Name}},
		},
	}}
}

func hasReadyEndpoint(slices []discoveryv1.EndpointSlice) bool {
	for _, slice := range slices {
		for _, endpoint := range slice.Endpoints {
			ready := endpoint.Conditions.Ready == nil || *endpoint.Conditions.Ready
			terminating := endpoint.Conditions.Terminating != nil && *endpoint.Conditions.Terminating
			if ready && !terminating {
				return true
			}
		}
	}
	return false
}

func priorityCondition(isvc *v1alpha1.InferenceService, status metav1.ConditionStatus, reason, message string) metav1.Condition {
	return metav1.Condition{Type: v1alpha1.ConditionPriorityApplied, Status: status, Reason: sanitizeReason(reason), Message: truncate(message), ObservedGeneration: isvc.Generation}
}

func missingPriorityCondition(isvc *v1alpha1.InferenceService, reason, message string) metav1.Condition {
	return priorityCondition(isvc, metav1.ConditionFalse, reason, message)
}

// isMissingCRD is retained as a narrow guard for API servers that return a
// resource-discovery error rather than a standard no-match error.
func isMissingCRD(err error) bool {
	return err != nil && (apiMeta.IsNoMatchError(err) || apierrors.IsNotFound(err))
}
