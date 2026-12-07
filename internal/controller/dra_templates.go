package controller

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"llm-platform/api/v1alpha1"
)

// A ResourceClaimTemplate cannot be changed after creation. Include the
// request in the name so updating it creates a new template and pod revision.
func versionedClaimTemplateName(isvc *v1alpha1.InferenceService) string {
	accelerator := isvc.Spec.Accelerator
	hash := sha256.Sum256([]byte(isvc.Name + "\x00" + accelerator.DeviceClassName + "\x00" + accelerator.MinimumMemory))
	prefix := strings.TrimRight(isvc.Name[:min(len(isvc.Name), 42)], "-")
	return fmt.Sprintf("%s-dra-%x", prefix, hash[:8])
}

func (r *InferenceServiceReconciler) preserveLegacyClaimTemplate(ctx context.Context, isvc *v1alpha1.InferenceService, desired *resourcev1.ResourceClaimTemplate) error {
	var legacy resourcev1.ResourceClaimTemplate
	key := client.ObjectKey{Namespace: isvc.Namespace, Name: isvc.Name}
	if err := r.liveReader().Get(ctx, key, &legacy); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("read legacy ResourceClaimTemplate: %w", err)
	}
	if metav1.IsControlledBy(&legacy, isvc) && apiequality.Semantic.DeepEqual(legacy.Spec, desired.Spec) {
		desired.Name = legacy.Name
	}
	return nil
}

func (r *InferenceServiceReconciler) cleanupClaimTemplates(ctx context.Context, isvc *v1alpha1.InferenceService, dep *appsv1.Deployment, pods []corev1.Pod) error {
	// An older ReplicaSet may still create pods until the new rollout has
	// caught up. Keep its template even if it has no live pod right now.
	if dep.Status.ObservedGeneration < dep.Generation || dep.Status.Replicas != dep.Status.UpdatedReplicas {
		return nil
	}
	var templates resourcev1.ResourceClaimTemplateList
	if err := r.List(ctx, &templates, client.InNamespace(isvc.Namespace), client.MatchingLabels(selectorLabels(isvc.Name))); err != nil {
		return fmt.Errorf("list resource claim templates: %w", err)
	}
	inUse := make(map[string]bool)
	addTemplateReferences(inUse, dep.Spec.Template.Spec.ResourceClaims)
	for _, pod := range pods {
		addTemplateReferences(inUse, pod.Spec.ResourceClaims)
	}
	for i := range templates.Items {
		template := &templates.Items[i]
		if !inUse[template.Name] && metav1.IsControlledBy(template, isvc) {
			if _, err := r.deleteOwnedChild(ctx, isvc, template); err != nil {
				return fmt.Errorf("delete obsolete ResourceClaimTemplate: %w", err)
			}
		}
	}
	return nil
}

func addTemplateReferences(inUse map[string]bool, claims []corev1.PodResourceClaim) {
	for _, claim := range claims {
		if claim.ResourceClaimTemplateName != nil {
			inUse[*claim.ResourceClaimTemplateName] = true
		}
	}
}
