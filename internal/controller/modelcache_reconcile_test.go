package controller

import (
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"llm-platform/api/v1alpha1"
)

func withSyntheticCache(i *v1alpha1.InferenceService) {
	i.Spec.ModelCache = &v1alpha1.ModelCacheSpec{
		Size:   "1Gi",
		Source: &v1alpha1.ModelSource{Synthetic: &v1alpha1.SyntheticSource{Size: "256Mi", Rate: "64Mi"}},
	}
}

func getPVC(t *testing.T, key types.NamespacedName) *corev1.PersistentVolumeClaim {
	t.Helper()
	var pvc corev1.PersistentVolumeClaim
	if err := k8sClient.Get(bg(), key, &pvc); err != nil {
		t.Fatalf("get PersistentVolumeClaim %s: %v", key, err)
	}
	return &pvc
}

// createPodWithPreloader plays the scheduler and kubelet for a pod that has the
// preloader init container.
func createPodWithPreloader(t *testing.T, ns, instance, name string, state corev1.ContainerState, last ...corev1.ContainerState) {
	t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{labelInstance: instance}},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: preloaderContainerName, Image: "x"}},
			Containers:     []corev1.Container{{Name: containerName, Image: "x"}},
		},
	}
	if err := k8sClient.Create(bg(), pod); err != nil {
		t.Fatalf("create pod: %v", err)
	}
	setPreloaderState(t, keyOf(ns, name), state, last...)
}

func setPreloaderState(t *testing.T, key types.NamespacedName, state corev1.ContainerState, last ...corev1.ContainerState) {
	t.Helper()
	var pod corev1.Pod
	if err := k8sClient.Get(bg(), key, &pod); err != nil {
		t.Fatal(err)
	}
	cs := corev1.ContainerStatus{Name: preloaderContainerName, Image: "x", State: state}
	if len(last) > 0 {
		cs.LastTerminationState = last[0]
	}
	pod.Status = corev1.PodStatus{Phase: corev1.PodPending, InitContainerStatuses: []corev1.ContainerStatus{cs}}
	if err := k8sClient.Status().Update(bg(), &pod); err != nil {
		t.Fatalf("update pod status: %v", err)
	}
}

func bindPVC(t *testing.T, key types.NamespacedName) {
	t.Helper()
	pvc := getPVC(t, key)
	// Play the volume controller: a bound claim also reports its capacity and modes.
	pvc.Status.Phase = corev1.ClaimBound
	pvc.Status.AccessModes = pvc.Spec.AccessModes
	pvc.Status.Capacity = pvc.Spec.Resources.Requests
	if err := k8sClient.Status().Update(bg(), pvc); err != nil {
		t.Fatalf("bind claim: %v", err)
	}
}

func cacheCondition(t *testing.T, key types.NamespacedName) *metav1.Condition {
	t.Helper()
	return meta.FindStatusCondition(getISVC(t, key).Status.Conditions, v1alpha1.ConditionModelCacheReady)
}

func TestCachedServiceCreatesVolumeAndPreloader(t *testing.T) {
	requireEnvtest(t)
	ns := newNamespace(t)
	key := keyOf(ns, "cached")
	isvc := createISVC(t, ns, "cached", withSyntheticCache)
	reconcileOnce(t, newReconciler(k8sClient), key)

	pvc := getPVC(t, keyOf(ns, "cached-model-cache"))
	if len(pvc.OwnerReferences) != 1 || pvc.OwnerReferences[0].UID != isvc.UID || !*pvc.OwnerReferences[0].Controller {
		t.Errorf("claim owner references = %+v, want a controller reference to the InferenceService", pvc.OwnerReferences)
	}
	if got := pvc.Spec.Resources.Requests.Storage(); got.String() != "1Gi" {
		t.Errorf("claim size = %s", got)
	}
	if len(pvc.Spec.AccessModes) != 1 || pvc.Spec.AccessModes[0] != corev1.ReadWriteOnce {
		t.Errorf("claim access modes = %v, want ReadWriteOnce", pvc.Spec.AccessModes)
	}

	dep := getDeployment(t, key)
	ps := dep.Spec.Template.Spec
	if len(ps.InitContainers) != 1 || ps.InitContainers[0].Name != preloaderContainerName || ps.InitContainers[0].Image != defaultPreloaderImage {
		t.Fatalf("init containers = %+v", ps.InitContainers)
	}
	if !contains(ps.InitContainers[0].Args, "--synthetic-size-bytes=268435456") {
		t.Errorf("preloader args = %v", ps.InitContainers[0].Args)
	}
	if len(ps.Volumes) != 1 || ps.Volumes[0].PersistentVolumeClaim.ClaimName != "cached-model-cache" {
		t.Errorf("volumes = %+v", ps.Volumes)
	}
	if ps.SecurityContext == nil || ps.SecurityContext.FSGroup == nil || *ps.SecurityContext.FSGroup != 65532 {
		t.Errorf("pod security context = %+v", ps.SecurityContext)
	}
	// Defaults: 1800s preload + 300s weight load + 300s slack.
	if dep.Spec.ProgressDeadlineSeconds == nil || *dep.Spec.ProgressDeadlineSeconds != 2400 {
		t.Errorf("progress deadline = %v, want 2400", dep.Spec.ProgressDeadlineSeconds)
	}
	if len(dep.Spec.Selector.MatchLabels) != 1 {
		t.Errorf("the selector must stay minimal: %v", dep.Spec.Selector.MatchLabels)
	}

	c := cacheCondition(t, key)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != "Empty" || !strings.Contains(c.Message, "bind") {
		t.Errorf("ModelCacheReady = %+v, want Empty while the claim is unbound", c)
	}
}

func TestCacheConditionFollowsTheVolumeAndThePreloader(t *testing.T) {
	requireEnvtest(t)
	ns := newNamespace(t)
	key := keyOf(ns, "walk")
	createISVC(t, ns, "walk", withSyntheticCache)
	r := newReconciler(k8sClient)
	reconcileOnce(t, r, key)

	expect := func(step, wantReason string, wantStatus metav1.ConditionStatus, wantInMsg string) {
		t.Helper()
		reconcileOnce(t, r, key)
		c := cacheCondition(t, key)
		if c == nil {
			t.Fatalf("%s: no ModelCacheReady condition", step)
		}
		if c.Reason != wantReason || c.Status != wantStatus || !strings.Contains(c.Message, wantInMsg) {
			t.Fatalf("%s: got %s/%s %q, want %s/%s containing %q", step, c.Status, c.Reason, c.Message, wantStatus, wantReason, wantInMsg)
		}
	}

	expect("claim pending", "Empty", metav1.ConditionFalse, "bind")

	bindPVC(t, keyOf(ns, "walk-model-cache"))
	expect("claim bound, no pod yet", "Empty", metav1.ConditionFalse, "first preloader")

	createPodWithPreloader(t, ns, "walk", "pod-a", corev1.ContainerState{Running: &corev1.ContainerStateRunning{}})
	expect("preloader running", "Populating", metav1.ConditionFalse, "pod-a")

	setPreloaderState(t, keyOf(ns, "pod-a"), corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"}})
	expect("preloader completed", "Ready", metav1.ConditionTrue, "verified by pod pod-a")

	// A newer pod whose preloader keeps failing (for example, a corrupt cache and an
	// unreachable origin) overrides the earlier success: the condition follows the
	// newest verification, not the oldest.
	createPodWithPreloader(t, ns, "walk", "pod-b",
		corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
		corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Message: "origin unreachable"}})
	expect("newer preloader failing", "Failed", metav1.ConditionFalse, "origin unreachable")
}

func TestRemovingTheCacheRemovesTheVolumeAndTheInitContainer(t *testing.T) {
	requireEnvtest(t)
	ns := newNamespace(t)
	key := keyOf(ns, "dropped")
	createISVC(t, ns, "dropped", withSyntheticCache)
	r := newReconciler(k8sClient)
	reconcileOnce(t, r, key)
	if len(getDeployment(t, key).Spec.Template.Spec.InitContainers) != 1 {
		t.Fatal("precondition: the preloader should be present")
	}

	updateISVC(t, key, func(i *v1alpha1.InferenceService) { i.Spec.ModelCache = nil })
	reconcileOnce(t, r, key)

	ps := getDeployment(t, key).Spec.Template.Spec
	if len(ps.InitContainers) != 0 || len(ps.Volumes) != 0 || len(ps.Containers[0].VolumeMounts) != 0 {
		t.Errorf("server-side apply must prune the cache from the pod template: init=%v volumes=%v mounts=%v",
			ps.InitContainers, ps.Volumes, ps.Containers[0].VolumeMounts)
	}
	if ps.SecurityContext != nil && ps.SecurityContext.FSGroup != nil {
		t.Errorf("fsGroup %d was not pruned", *ps.SecurityContext.FSGroup)
	}
	dep := getDeployment(t, key)
	if dep.Spec.ProgressDeadlineSeconds == nil || *dep.Spec.ProgressDeadlineSeconds != 600 {
		t.Errorf("progress deadline = %v, want it back at the API default of 600", dep.Spec.ProgressDeadlineSeconds)
	}

	// envtest has no PVC-protection controller, so the claim may linger with a
	// deletion timestamp. Either way it must be on its way out.
	var pvc corev1.PersistentVolumeClaim
	err := k8sClient.Get(bg(), keyOf(ns, "dropped-model-cache"), &pvc)
	if err == nil && pvc.DeletionTimestamp.IsZero() {
		t.Error("the cache claim must be deleted when the spec stops asking for a cache")
	}
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	if cacheCondition(t, key) != nil {
		t.Error("the ModelCacheReady condition must be removed")
	}
}

func TestEphemeralCacheCreatesNoClaim(t *testing.T) {
	requireEnvtest(t)
	ns := newNamespace(t)
	key := keyOf(ns, "ephemeral")
	createISVC(t, ns, "ephemeral", func(i *v1alpha1.InferenceService) {
		withSyntheticCache(i)
		i.Spec.ModelCache.Persistence = v1alpha1.PersistenceEphemeral
	})
	reconcileOnce(t, newReconciler(k8sClient), key)

	var pvc corev1.PersistentVolumeClaim
	if err := k8sClient.Get(bg(), keyOf(ns, "ephemeral-model-cache"), &pvc); !apierrors.IsNotFound(err) {
		t.Errorf("an ephemeral cache needs no claim, got %v", err)
	}
	vols := getDeployment(t, key).Spec.Template.Spec.Volumes
	if len(vols) != 1 || vols[0].EmptyDir == nil || vols[0].EmptyDir.SizeLimit.String() != "1Gi" {
		t.Fatalf("volumes = %+v", vols)
	}
	if c := cacheCondition(t, key); c == nil || c.Reason != "Empty" || !strings.Contains(c.Message, "first preloader") {
		t.Errorf("ModelCacheReady = %+v", c)
	}
}

func TestChangingTheCacheSourceUpdatesThePreloader(t *testing.T) {
	requireEnvtest(t)
	ns := newNamespace(t)
	key := keyOf(ns, "resource")
	createISVC(t, ns, "resource", withSyntheticCache)
	r := newReconciler(k8sClient)
	reconcileOnce(t, r, key)

	updateISVC(t, key, func(i *v1alpha1.InferenceService) {
		i.Spec.ModelCache.Source.Synthetic.Size = "512Mi"
		i.Spec.ModelCache.Verify = v1alpha1.VerifyChecksum
	})
	reconcileOnce(t, r, key)

	args := getDeployment(t, key).Spec.Template.Spec.InitContainers[0].Args
	if !contains(args, "--synthetic-size-bytes=536870912") || contains(args, "--synthetic-size-bytes=268435456") {
		t.Errorf("the new size was not applied cleanly: %v", args)
	}
	if !contains(args, "--verify=checksum") || contains(args, "--verify=size") {
		t.Errorf("the verify mode was not applied cleanly: %v", args)
	}
}

func TestStorageClassAndAccessModeReachTheClaim(t *testing.T) {
	requireEnvtest(t)
	ns := newNamespace(t)
	createISVC(t, ns, "shared", func(i *v1alpha1.InferenceService) {
		withSyntheticCache(i)
		i.Spec.ModelCache.StorageClassName = ptr.To("nfs-client")
		i.Spec.ModelCache.AccessMode = v1alpha1.AccessModeReadWriteMany
	})
	reconcileOnce(t, newReconciler(k8sClient), keyOf(ns, "shared"))

	pvc := getPVC(t, keyOf(ns, "shared-model-cache"))
	if pvc.Spec.StorageClassName == nil || *pvc.Spec.StorageClassName != "nfs-client" {
		t.Errorf("storage class = %v", pvc.Spec.StorageClassName)
	}
	if len(pvc.Spec.AccessModes) != 1 || pvc.Spec.AccessModes[0] != corev1.ReadWriteMany {
		t.Errorf("access modes = %v", pvc.Spec.AccessModes)
	}
}

func TestSteadyStateWithACacheMakesNoEffectiveWrites(t *testing.T) {
	requireEnvtest(t)
	ns := newNamespace(t)
	key := keyOf(ns, "quiet-cache")
	createISVC(t, ns, "quiet-cache", withSyntheticCache)

	cc := &countingClient{Client: k8sClient}
	r := newReconciler(cc)
	reconcileOnce(t, r, key)
	reconcileOnce(t, r, key)

	versions := func() [4]string {
		return [4]string{
			getISVC(t, key).ResourceVersion,
			getDeployment(t, key).ResourceVersion,
			getService(t, key).ResourceVersion,
			getPVC(t, keyOf(ns, "quiet-cache-model-cache")).ResourceVersion,
		}
	}
	before, snap := versions(), cc.snapshot()

	const rounds = 5
	for i := 0; i < rounds; i++ {
		reconcileOnce(t, r, key)
	}
	after, now := versions(), cc.snapshot()

	if before != after {
		t.Errorf("resourceVersions changed in a steady state: before %v, after %v", before, after)
	}
	d := writeCounts{now.patches - snap.patches, now.creates - snap.creates, now.updates - snap.updates, now.deletes - snap.deletes, now.statusWrites - snap.statusWrites}
	if d.creates != 0 || d.updates != 0 || d.deletes != 0 || d.statusWrites != 0 {
		t.Errorf("steady state wrote: %+v", d)
	}
	if d.patches != 3*rounds {
		t.Errorf("apply patches = %d over %d reconciles, want %d (claim, Deployment, and Service; envtest does not install the InferencePool CRD)", d.patches, rounds, 3*rounds)
	}
	t.Logf("steady state with a cache, per reconcile: %d server-side apply requests (no-ops), %d status writes, %d creates/updates/deletes",
		d.patches/rounds, d.statusWrites/rounds, d.creates+d.updates+d.deletes)
}

func TestServicesWithoutACacheDoNotTouchClaims(t *testing.T) {
	requireEnvtest(t)
	ns := newNamespace(t)
	key := keyOf(ns, "nocache")
	createISVC(t, ns, "nocache", nil)

	// A claim with the same name that this service does not own must survive.
	foreign := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "nocache-model-cache", Namespace: ns},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: *mustQuantity("1Gi")}},
		},
	}
	if err := k8sClient.Create(bg(), foreign); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, newReconciler(k8sClient), key)

	pvc := getPVC(t, keyOf(ns, "nocache-model-cache"))
	if !pvc.DeletionTimestamp.IsZero() {
		t.Error("the operator deleted a claim it does not own")
	}
	var dep appsv1.Deployment
	if err := k8sClient.Get(bg(), key, &dep); err != nil {
		t.Fatal(err)
	}
	if len(dep.Spec.Template.Spec.Volumes) != 0 {
		t.Error("a service without a cache must have no volumes")
	}
}

func mustQuantity(s string) *resource.Quantity {
	q := resource.MustParse(s)
	return &q
}
