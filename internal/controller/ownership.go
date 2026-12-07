package controller

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"llm-platform/api/v1alpha1"
)

func (r *InferenceServiceReconciler) liveReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// applyOwnedChild checks ownership before applying an existing object. Use
// server-side apply on the first write so the manager owns only desired fields.
func (r *InferenceServiceReconciler) applyOwnedChild(ctx context.Context, owner *v1alpha1.InferenceService, desired client.Object) error {
	current := desired.DeepCopyObject().(client.Object)
	current.SetOwnerReferences(nil)
	key := client.ObjectKeyFromObject(desired)
	err := r.liveReader().Get(ctx, key, current)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err == nil {
		if !metav1.IsControlledBy(current, owner) {
			return fmt.Errorf("object %s already exists and is not owned by this InferenceService", key)
		}
		desired.SetResourceVersion(current.GetResourceVersion())
	}
	patch, err := serverSideApplyPatch(desired)
	if err != nil {
		return err
	}
	return r.Patch(ctx, desired, patch, client.FieldOwner(fieldOwner), client.ForceOwnership)
}

// deleteOwnedChild reports whether the child was still present at the read.
// In particular, an object with finalizers may outlive a successful Delete.
func (r *InferenceServiceReconciler) deleteOwnedChild(ctx context.Context, owner *v1alpha1.InferenceService, child client.Object) (bool, error) {
	if err := r.liveReader().Get(ctx, client.ObjectKeyFromObject(child), child); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(child, owner) {
		return false, nil
	}
	if child.GetDeletionTimestamp() == nil {
		uid := child.GetUID()
		if err := r.Delete(ctx, child, client.Preconditions{UID: &uid}); err != nil {
			return false, client.IgnoreNotFound(err)
		}
	}
	return true, nil
}
