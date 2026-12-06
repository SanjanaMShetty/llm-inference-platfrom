// Package controller reconciles InferenceService objects into a Deployment and a
// Service, and reports what the cluster is actually doing back in status.
package controller

import (
	"context"
	"encoding/json"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"llm-platform/api/v1alpha1"
)

func serverSideApplyPatch(obj any) (client.Patch, error) {
	data, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	return client.RawPatch(types.ApplyPatchType, data), nil
}

const (
	// fieldOwner applies the full desired state, minus spec.replicas.
	fieldOwner = "llm-platform-operator"
	// fieldOwnerBootstrap applies spec.replicas exactly once, so that the operator
	// itself never owns it and an autoscaler can.
	fieldOwnerBootstrap = "llm-platform-operator-bootstrap"
)

// InferenceServiceReconciler reconciles InferenceService objects.
type InferenceServiceReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// PreloaderImage is the image of the model-cache init container. Empty means
	// the built-in default.
	PreloaderImage string
	// RESTMapper discovers whether the optional KEDA ScaledObject API is installed.
	RESTMapper meta.RESTMapper
	// EndpointPickerService is the same-namespace llm-d EPP Service referenced by
	// generated InferencePools. The standalone router chart defaults to release-epp.
	EndpointPickerService string
	// EndpointPickerPort is the EPP gRPC service port (9002 in llm-d-router v1.1.0).
	EndpointPickerPort int32
}

// +kubebuilder:rbac:groups=inference.llmplatform.dev,resources=inferenceservices,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=inference.llmplatform.dev,resources=inferenceservices/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups=resource.k8s.io,resources=resourceclaimtemplates,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=resource.k8s.io,resources=resourceclaims,verbs=get;list;watch
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=get;list;watch
// +kubebuilder:rbac:groups=keda.sh,resources=scaledobjects,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=inference.networking.k8s.io,resources=inferencepools,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=llm-d.ai,resources=inferenceobjectives,verbs=get;list;watch;create;update;patch;delete

// Reconcile drives one InferenceService toward its spec and records the result.
func (r *InferenceServiceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var isvc v1alpha1.InferenceService
	if err := r.Get(ctx, req.NamespacedName, &isvc); err != nil {
		// Deleted: the Deployment and Service carry owner references, so the
		// garbage collector removes them. No finalizer is needed.
		if apierrors.IsNotFound(err) {
			recordInferenceServicePhase(req.Namespace, req.Name, "")
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !isvc.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	// The cache volume comes first: pods that reference it wait for it.
	pvc, applyErr := r.reconcileModelCache(ctx, &isvc)
	var dep *appsv1.Deployment
	if applyErr == nil {
		dep, applyErr = r.applyChildren(ctx, &isvc)
	}
	if applyErr != nil {
		logger.Error(applyErr, "failed to apply desired state")
	}

	var pods []corev1.Pod
	if dep != nil {
		var podList corev1.PodList
		if err := r.List(ctx, &podList,
			client.InNamespace(isvc.Namespace),
			client.MatchingLabels(selectorLabels(isvc.Name))); err != nil {
			return ctrl.Result{}, fmt.Errorf("list pods: %w", err)
		}
		pods = podList.Items
	}

	auto := autoscalingResult{condition: autoCondition(&isvc, metav1.ConditionUnknown, "WaitingForDeployment", "waiting for the InferenceService Deployment to reconcile")}
	priority := priorityResult{}
	if applyErr == nil {
		auto = r.reconcileAutoscaler(ctx, &isvc)
		priority = r.reconcilePriority(ctx, &isvc)
	}
	allocatedDevices, err := r.allocatedDevices(ctx, pods)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("read allocated DRA devices: %w", err)
	}
	newStatus := buildStatus(isvc.Status, &isvc, observation{dep: dep, pods: pods, pvc: pvc, applyErr: applyErr, autoscaling: auto.condition, priority: priority.condition, devices: allocatedDevices})
	if !apiequality.Semantic.DeepEqual(isvc.Status, newStatus) {
		isvc.Status = newStatus
		if err := r.Status().Update(ctx, &isvc); err != nil {
			return ctrl.Result{}, fmt.Errorf("update status: %w", err)
		}
	}
	recordInferenceServicePhase(isvc.Namespace, isvc.Name, string(newStatus.Phase))

	// A failed apply is returned so controller-runtime retries with backoff.
	if applyErr != nil {
		return ctrl.Result{}, applyErr
	}
	if priority.err != nil {
		return ctrl.Result{RequeueAfter: priority.requeue}, priority.err
	}
	requeue := auto.requeue
	if priority.requeue > 0 && (requeue == 0 || priority.requeue < requeue) {
		requeue = priority.requeue
	}
	return ctrl.Result{RequeueAfter: requeue}, auto.err
}

// applyChildren server-side-applies the Deployment and Service and returns the
// Deployment as the API server now holds it.
func (r *InferenceServiceReconciler) applyChildren(ctx context.Context, isvc *v1alpha1.InferenceService) (*appsv1.Deployment, error) {
	claimTemplate, err := buildResourceClaimTemplate(isvc)
	if err != nil {
		return nil, err
	}
	if claimTemplate != nil {
		if err := controllerutil.SetControllerReference(isvc, claimTemplate, r.Scheme); err != nil {
			return nil, fmt.Errorf("set owner on ResourceClaimTemplate: %w", err)
		}
		claimPatch, err := serverSideApplyPatch(claimTemplate)
		if err != nil {
			return nil, fmt.Errorf("marshal ResourceClaimTemplate apply patch: %w", err)
		}
		if err := r.Patch(ctx, claimTemplate, claimPatch, client.FieldOwner(fieldOwner), client.ForceOwnership); err != nil {
			return nil, fmt.Errorf("apply ResourceClaimTemplate: %w", err)
		}
	} else {
		stale := &resourcev1.ResourceClaimTemplate{}
		stale.Name = isvc.Name
		stale.Namespace = isvc.Namespace
		if err := r.Get(ctx, client.ObjectKey{Namespace: isvc.Namespace, Name: isvc.Name}, stale); err != nil {
			if !apierrors.IsNotFound(err) {
				return nil, fmt.Errorf("get obsolete ResourceClaimTemplate: %w", err)
			}
		} else if err := r.Delete(ctx, stale); err != nil {
			return nil, fmt.Errorf("delete obsolete ResourceClaimTemplate: %w", err)
		}
	}

	dep, err := buildDeploymentWith(isvc, buildOptions{preloaderImage: r.PreloaderImage})
	if err != nil {
		return nil, err
	}
	if err := controllerutil.SetControllerReference(isvc, dep, r.Scheme); err != nil {
		return nil, fmt.Errorf("set owner on Deployment: %w", err)
	}
	applyPatch, err := serverSideApplyPatch(dep)
	if err != nil {
		return nil, fmt.Errorf("marshal Deployment apply patch: %w", err)
	}
	if err := r.Patch(ctx, dep, applyPatch, client.FieldOwner(fieldOwner), client.ForceOwnership); err != nil {
		return nil, fmt.Errorf("apply Deployment: %w", err)
	}
	// dep now holds the server's version, including managedFields and status.

	svc := buildService(isvc)
	if err := controllerutil.SetControllerReference(isvc, svc, r.Scheme); err != nil {
		return dep, fmt.Errorf("set owner on Service: %w", err)
	}
	applyPatch, err = serverSideApplyPatch(svc)
	if err != nil {
		return dep, fmt.Errorf("marshal Service apply patch: %w", err)
	}
	if err := r.Patch(ctx, svc, applyPatch, client.FieldOwner(fieldOwner), client.ForceOwnership); err != nil {
		return dep, fmt.Errorf("apply Service: %w", err)
	}

	// Nobody owns spec.replicas yet: this Deployment was just created. Set the
	// initial count once, as a separate field manager. After this, an autoscaler
	// (or kubectl scale) owns it and the operator never touches it again.
	if !replicasOwned(dep) {
		replicas := initialReplicas(isvc)
		if err := r.bootstrapReplicas(ctx, dep, replicas); err != nil {
			return dep, fmt.Errorf("set initial replicas: %w", err)
		}
		dep.Spec.Replicas = &replicas
	}
	return dep, nil
}

// reconcileModelCache keeps the cache volume in line with the spec. It returns the
// claim as the API server holds it, or nil when the service has no persistent cache.
//
// When the spec stops asking for a cache, the claim this operator created is
// deleted. It is a cache: its contents can always be fetched again. Kubernetes
// keeps the claim until no pod uses it, so a running server is not pulled from
// under its pods.
func (r *InferenceServiceReconciler) reconcileModelCache(ctx context.Context, isvc *v1alpha1.InferenceService) (*corev1.PersistentVolumeClaim, error) {
	key := types.NamespacedName{Namespace: isvc.Namespace, Name: cacheClaimName(isvc.Name)}

	mc := isvc.Spec.ModelCache
	if mc == nil || !cachePersistent(mc) {
		return r.deleteModelCacheClaim(ctx, isvc, key)
	}
	return r.applyModelCacheClaim(ctx, isvc)
}

func (r *InferenceServiceReconciler) deleteModelCacheClaim(ctx context.Context, isvc *v1alpha1.InferenceService, key types.NamespacedName) (*corev1.PersistentVolumeClaim, error) {
	var existing corev1.PersistentVolumeClaim
	err := r.Get(ctx, key, &existing)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get cache claim: %w", err)
	}
	if metav1.IsControlledBy(&existing, isvc) && existing.DeletionTimestamp.IsZero() {
		if err := r.Delete(ctx, &existing); client.IgnoreNotFound(err) != nil {
			return nil, fmt.Errorf("delete cache claim: %w", err)
		}
	}
	return nil, nil
}

func (r *InferenceServiceReconciler) applyModelCacheClaim(ctx context.Context, isvc *v1alpha1.InferenceService) (*corev1.PersistentVolumeClaim, error) {
	pvc, err := buildModelCachePVC(isvc)
	if err != nil {
		return nil, err
	}
	if err := controllerutil.SetControllerReference(isvc, pvc, r.Scheme); err != nil {
		return nil, fmt.Errorf("set owner on cache claim: %w", err)
	}
	applyPatch, err := serverSideApplyPatch(pvc)
	if err != nil {
		return nil, fmt.Errorf("marshal cache claim apply patch: %w", err)
	}
	if err := r.Patch(ctx, pvc, applyPatch, client.FieldOwner(fieldOwner), client.ForceOwnership); err != nil {
		return nil, fmt.Errorf("apply cache claim: %w", err)
	}
	return pvc, nil
}

func (r *InferenceServiceReconciler) bootstrapReplicas(ctx context.Context, dep *appsv1.Deployment, replicas int32) error {
	patch := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": appsv1.SchemeGroupVersion.String(),
		"kind":       "Deployment",
		"metadata": map[string]interface{}{
			"name":      dep.Name,
			"namespace": dep.Namespace,
		},
		"spec": map[string]interface{}{
			"replicas": int64(replicas),
		},
	}}
	applyPatch, err := serverSideApplyPatch(patch)
	if err != nil {
		return fmt.Errorf("marshal replica apply patch: %w", err)
	}
	return r.Patch(ctx, patch, applyPatch, client.FieldOwner(fieldOwnerBootstrap), client.ForceOwnership)
}

// replicasOwned reports whether any field manager owns spec.replicas.
func replicasOwned(dep *appsv1.Deployment) bool {
	for _, mf := range dep.ManagedFields {
		if mf.FieldsV1 == nil {
			continue
		}
		var fields map[string]interface{}
		if err := json.Unmarshal(mf.FieldsV1.GetRawBytes(), &fields); err != nil {
			continue
		}
		spec, ok := fields["f:spec"].(map[string]interface{})
		if !ok {
			continue
		}
		if _, ok := spec["f:replicas"]; ok {
			return true
		}
	}
	return false
}

// podToInferenceService maps a pod event to the InferenceService that owns it.
func podToInferenceService(_ context.Context, obj client.Object) []reconcile.Request {
	name := obj.GetLabels()[labelInstance]
	if name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: obj.GetNamespace(), Name: name}}}
}

// SetupWithManager registers the controller and its watches.
func (r *InferenceServiceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("inferenceservice").
		// Only spec changes matter for the InferenceService itself; ignoring
		// status-only updates stops the operator reacting to its own writes.
		For(&v1alpha1.InferenceService{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.PersistentVolumeClaim{}).
		Owns(&resourcev1.ResourceClaimTemplate{}).
		// Pods are owned by a ReplicaSet, not by us, so map them by label.
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(podToInferenceService)).
		Complete(r)
}
