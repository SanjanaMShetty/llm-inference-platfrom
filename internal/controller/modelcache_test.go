package controller

import (
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"llm-platform/api/v1alpha1"
)

func cachedISVC() *v1alpha1.InferenceService {
	i := testISVC()
	i.Spec.ModelCache = &v1alpha1.ModelCacheSpec{
		Size:                  "1Gi",
		Persistence:           v1alpha1.PersistencePersistent,
		Preload:               ptr.To(true),
		Verify:                v1alpha1.VerifySize,
		PreloadTimeoutSeconds: 600,
		Source: &v1alpha1.ModelSource{Synthetic: &v1alpha1.SyntheticSource{
			Size: "256Mi", Rate: "64Mi", Files: 4,
		}},
	}
	return i
}

func TestModelSlug(t *testing.T) {
	cases := map[string]string{
		"facebook/opt-125m": "facebook--opt-125m",
		"llama3.2:1b":       "llama3.2-1b",
		"fake-llm":          "fake-llm",
		"/leading":          "leading",
		"a b  c":            "a-b-c",
		"":                  "model",
		"../../etc":         "etc",
		"...":               "model",
		"Org/Model_v2.1":    "Org--Model_v2.1",
	}
	for in, want := range cases {
		if got := modelSlug(in); got != want {
			t.Errorf("modelSlug(%q) = %q, want %q", in, got, want)
		}
	}
	if got := modelSlug(strings.Repeat("a", 500)); len(got) != 120 {
		t.Errorf("a long model id must be cut to 120 characters, got %d", len(got))
	}
	for _, in := range []string{"x/y", "a:b", "../z", "weird name!"} {
		got := modelSlug(in)
		if strings.ContainsAny(got, "/ :!") || strings.HasPrefix(got, ".") || strings.HasPrefix(got, "-") {
			t.Errorf("modelSlug(%q) = %q is not a safe directory name", in, got)
		}
	}
}

func TestBuildModelCachePVC(t *testing.T) {
	isvc := cachedISVC()
	pvc, err := buildModelCachePVC(isvc)
	if err != nil {
		t.Fatal(err)
	}
	if pvc.Name != "demo-model-cache" || pvc.Namespace != "ns" {
		t.Errorf("identity = %s/%s", pvc.Namespace, pvc.Name)
	}
	if got := pvc.Spec.Resources.Requests.Storage(); got.String() != "1Gi" {
		t.Errorf("size = %s", got)
	}
	if !reflect.DeepEqual(pvc.Spec.AccessModes, []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}) {
		t.Errorf("access modes = %v, want the ReadWriteOnce default", pvc.Spec.AccessModes)
	}
	if pvc.Spec.StorageClassName != nil {
		t.Errorf("storage class = %v, want nil so the cluster default applies", *pvc.Spec.StorageClassName)
	}
	if pvc.Labels[labelInstance] != "demo" {
		t.Errorf("labels = %v", pvc.Labels)
	}

	isvc.Spec.ModelCache.AccessMode = v1alpha1.AccessModeReadWriteMany
	isvc.Spec.ModelCache.StorageClassName = ptr.To("nfs")
	pvc, err = buildModelCachePVC(isvc)
	if err != nil {
		t.Fatal(err)
	}
	if pvc.Spec.AccessModes[0] != corev1.ReadWriteMany || pvc.Spec.StorageClassName == nil || *pvc.Spec.StorageClassName != "nfs" {
		t.Errorf("spec = %+v", pvc.Spec)
	}
	if pvc.Spec.StorageClassName == isvc.Spec.ModelCache.StorageClassName {
		t.Error("the claim must not alias the pointer held by the spec")
	}

	isvc.Spec.ModelCache.Size = "lots"
	if _, err := buildModelCachePVC(isvc); err == nil {
		t.Error("an unparsable size must be an error")
	}
}

func TestPreloaderContainerArgs(t *testing.T) {
	c, err := preloaderContainer(cachedISVC(), "pre:test")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"fetch", "--root=/models", "--model-slug=fake-llm", "--verify=size", "--timeout=600s",
		"--synthetic-size-bytes=268435456", "--synthetic-seed=fake-llm", "--synthetic-files=4",
		"--synthetic-rate-bytes-per-sec=67108864",
	}
	if !reflect.DeepEqual(c.Args, want) {
		t.Fatalf("args =\n%v\nwant\n%v", c.Args, want)
	}
	if c.Name != preloaderContainerName || c.Image != "pre:test" {
		t.Errorf("container = %s %s", c.Name, c.Image)
	}
	if len(c.VolumeMounts) != 1 || c.VolumeMounts[0].MountPath != "/models" || c.VolumeMounts[0].ReadOnly {
		t.Errorf("the preloader needs a writable mount: %+v", c.VolumeMounts)
	}
	if len(c.Env) != 1 || c.Env[0].Name != "POD_NAME" || c.Env[0].ValueFrom.FieldRef.FieldPath != "metadata.name" {
		t.Errorf("env = %+v, want POD_NAME from the downward API", c.Env)
	}
	sc := c.SecurityContext
	if sc == nil || *sc.RunAsUser != 65532 || !*sc.RunAsNonRoot || !*sc.ReadOnlyRootFilesystem || *sc.AllowPrivilegeEscalation {
		t.Errorf("security context = %+v", sc)
	}
	if c.TerminationMessagePolicy != corev1.TerminationMessageFallbackToLogsOnError {
		t.Errorf("termination message policy = %s", c.TerminationMessagePolicy)
	}
}

func TestPreloaderContainerVariants(t *testing.T) {
	t.Run("checksum mode", func(t *testing.T) {
		isvc := cachedISVC()
		isvc.Spec.ModelCache.Verify = v1alpha1.VerifyChecksum
		c, err := preloaderContainer(isvc, "p")
		if err != nil {
			t.Fatal(err)
		}
		if !contains(c.Args, "--verify=checksum") {
			t.Errorf("args = %v", c.Args)
		}
	})
	t.Run("default files and no rate", func(t *testing.T) {
		isvc := cachedISVC()
		isvc.Spec.ModelCache.Source.Synthetic = &v1alpha1.SyntheticSource{Size: "1Gi"}
		c, err := preloaderContainer(isvc, "p")
		if err != nil {
			t.Fatal(err)
		}
		if !contains(c.Args, "--synthetic-files=4") || !contains(c.Args, "--synthetic-size-bytes=1073741824") {
			t.Errorf("args = %v", c.Args)
		}
		for _, a := range c.Args {
			if strings.HasPrefix(a, "--synthetic-rate") {
				t.Errorf("an unthrottled source must not pass a rate: %v", c.Args)
			}
		}
	})
	t.Run("manifest source", func(t *testing.T) {
		isvc := cachedISVC()
		isvc.Spec.ModelCache.Source = &v1alpha1.ModelSource{ManifestURL: "https://example.com/m.json"}
		c, err := preloaderContainer(isvc, "p")
		if err != nil {
			t.Fatal(err)
		}
		if !contains(c.Args, "--manifest-url=https://example.com/m.json") {
			t.Errorf("args = %v", c.Args)
		}
		for _, a := range c.Args {
			if strings.HasPrefix(a, "--synthetic") {
				t.Errorf("a manifest source must not pass synthetic flags: %v", c.Args)
			}
		}
	})
	t.Run("errors", func(t *testing.T) {
		cases := map[string]func(*v1alpha1.ModelCacheSpec){
			"no source":    func(m *v1alpha1.ModelCacheSpec) { m.Source = nil },
			"empty source": func(m *v1alpha1.ModelCacheSpec) { m.Source = &v1alpha1.ModelSource{} },
			"both sources": func(m *v1alpha1.ModelCacheSpec) { m.Source.ManifestURL = "https://x/y" },
			"bad size":     func(m *v1alpha1.ModelCacheSpec) { m.Source.Synthetic.Size = "huge" },
			"bad rate":     func(m *v1alpha1.ModelCacheSpec) { m.Source.Synthetic.Rate = "fast" },
		}
		for name, mutate := range cases {
			isvc := cachedISVC()
			mutate(isvc.Spec.ModelCache)
			if _, err := preloaderContainer(isvc, "p"); err == nil {
				t.Errorf("%s: expected an error", name)
			}
		}
	})
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestDeploymentWithPersistentCache(t *testing.T) {
	isvc := cachedISVC()
	dep, err := buildDeploymentWith(isvc, buildOptions{preloaderImage: "pre:test"})
	if err != nil {
		t.Fatal(err)
	}
	ps := dep.Spec.Template.Spec

	if len(ps.Volumes) != 1 || ps.Volumes[0].PersistentVolumeClaim == nil || ps.Volumes[0].PersistentVolumeClaim.ClaimName != "demo-model-cache" {
		t.Fatalf("volumes = %+v", ps.Volumes)
	}
	if len(ps.InitContainers) != 1 || ps.InitContainers[0].Name != preloaderContainerName || ps.InitContainers[0].Image != "pre:test" {
		t.Fatalf("init containers = %+v", ps.InitContainers)
	}
	if len(ps.Containers) != 1 || ps.Containers[0].Name != containerName {
		t.Fatalf("containers = %+v", ps.Containers)
	}
	m := ps.Containers[0].VolumeMounts
	if len(m) != 1 || m[0].MountPath != "/models" || !m[0].ReadOnly {
		t.Errorf("the model server must mount the cache read-only when a preloader fills it: %+v", m)
	}
	if ps.SecurityContext == nil || *ps.SecurityContext.FSGroup != 65532 || *ps.SecurityContext.FSGroupChangePolicy != corev1.FSGroupChangeOnRootMismatch {
		t.Errorf("pod security context = %+v", ps.SecurityContext)
	}
	// 600s preload + 300s weight load + 300s slack.
	if dep.Spec.ProgressDeadlineSeconds == nil || *dep.Spec.ProgressDeadlineSeconds != 1200 {
		t.Errorf("progress deadline = %v, want 1200", dep.Spec.ProgressDeadlineSeconds)
	}
	if len(dep.Spec.Selector.MatchLabels) != 1 {
		t.Errorf("the selector must stay minimal: %v", dep.Spec.Selector.MatchLabels)
	}
}

func TestDefaultPreloaderImage(t *testing.T) {
	dep, err := buildDeployment(cachedISVC())
	if err != nil {
		t.Fatal(err)
	}
	if got := dep.Spec.Template.Spec.InitContainers[0].Image; got != defaultPreloaderImage {
		t.Errorf("image = %q, want the default %q", got, defaultPreloaderImage)
	}
}

func TestDeploymentWithEphemeralCache(t *testing.T) {
	isvc := cachedISVC()
	isvc.Spec.ModelCache.Persistence = v1alpha1.PersistenceEphemeral
	dep, err := buildDeployment(isvc)
	if err != nil {
		t.Fatal(err)
	}
	vols := dep.Spec.Template.Spec.Volumes
	if len(vols) != 1 || vols[0].EmptyDir == nil || vols[0].PersistentVolumeClaim != nil {
		t.Fatalf("volumes = %+v, want one emptyDir and no claim", vols)
	}
	if vols[0].EmptyDir.SizeLimit == nil || vols[0].EmptyDir.SizeLimit.String() != "1Gi" {
		t.Errorf("size limit = %v", vols[0].EmptyDir.SizeLimit)
	}
	if len(dep.Spec.Template.Spec.InitContainers) != 1 {
		t.Error("an ephemeral cache is still preloaded, once per pod")
	}
}

func TestDeploymentCacheWithoutPreload(t *testing.T) {
	isvc := cachedISVC()
	isvc.Spec.ModelCache.Preload = ptr.To(false)
	isvc.Spec.ModelCache.Source = nil
	isvc.Spec.Backend = v1alpha1.BackendVLLM
	isvc.Spec.Model = "facebook/opt-125m"
	dep, err := buildDeployment(isvc)
	if err != nil {
		t.Fatal(err)
	}
	ps := dep.Spec.Template.Spec
	if len(ps.InitContainers) != 0 {
		t.Errorf("no preloader expected: %+v", ps.InitContainers)
	}
	c := ps.Containers[0]
	if len(c.VolumeMounts) != 1 || c.VolumeMounts[0].ReadOnly {
		t.Errorf("the server fills the cache itself, so the mount must be writable: %+v", c.VolumeMounts)
	}
	if c.Args[0] != "facebook/opt-125m" {
		t.Errorf("without a preloader vLLM is given the model id, got %q", c.Args[0])
	}
	if len(c.Env) != 1 || c.Env[0].Name != "HF_HOME" || c.Env[0].Value != "/models/hf" {
		t.Errorf("env = %+v, want HF_HOME under the cache", c.Env)
	}
	if dep.Spec.ProgressDeadlineSeconds != nil {
		t.Errorf("progress deadline = %d, want it left to the default", *dep.Spec.ProgressDeadlineSeconds)
	}
}

func TestVLLMReadsThePreloadedDirectoryOffline(t *testing.T) {
	isvc := cachedISVC()
	isvc.Spec.Backend = v1alpha1.BackendVLLM
	isvc.Spec.Model = "facebook/opt-125m"
	dep, err := buildDeployment(isvc)
	if err != nil {
		t.Fatal(err)
	}
	c := dep.Spec.Template.Spec.Containers[0]
	if c.Args[0] != "/models/facebook--opt-125m" {
		t.Errorf("vLLM args[0] = %q, want the preloaded directory", c.Args[0])
	}
	if len(c.Args) < 7 || c.Args[5] != "--served-model-name" || c.Args[6] != "facebook/opt-125m" {
		t.Errorf("preloaded vLLM must keep its public model ID, got %v", c.Args)
	}
	if len(c.Env) != 1 || c.Env[0].Name != "HF_HUB_OFFLINE" || c.Env[0].Value != "1" {
		t.Errorf("env = %+v, want HF_HUB_OFFLINE=1", c.Env)
	}
	// The preloader must write to the same directory the server reads.
	pre := dep.Spec.Template.Spec.InitContainers[0]
	if !contains(pre.Args, "--model-slug=facebook--opt-125m") || !contains(pre.Args, "--root=/models") {
		t.Errorf("preloader args = %v", pre.Args)
	}
}

func TestOllamaCacheUsesItsOwnDirectory(t *testing.T) {
	isvc := cachedISVC()
	isvc.Spec.Backend = v1alpha1.BackendOllama
	isvc.Spec.ModelCache.Preload = ptr.To(false)
	dep, err := buildDeployment(isvc)
	if err != nil {
		t.Fatal(err)
	}
	env := dep.Spec.Template.Spec.Containers[0].Env
	if len(env) != 1 || env[0].Name != "OLLAMA_MODELS" || env[0].Value != "/models/ollama" {
		t.Errorf("env = %+v", env)
	}
}

func TestFakeBackendIsUnchangedByTheCache(t *testing.T) {
	plain, err := buildDeployment(testISVC())
	if err != nil {
		t.Fatal(err)
	}
	cached, err := buildDeployment(cachedISVC())
	if err != nil {
		t.Fatal(err)
	}
	a, b := plain.Spec.Template.Spec.Containers[0], cached.Spec.Template.Spec.Containers[0]
	if !reflect.DeepEqual(a.Args, b.Args) || !reflect.DeepEqual(a.Env, b.Env) {
		t.Errorf("the fake backend's args and env must not change: %v %v vs %v %v", a.Args, a.Env, b.Args, b.Env)
	}
}

func TestNoCacheMeansNoCacheMachinery(t *testing.T) {
	dep, err := buildDeployment(testISVC())
	if err != nil {
		t.Fatal(err)
	}
	ps := dep.Spec.Template.Spec
	if ps.InitContainers != nil || ps.Volumes != nil || ps.SecurityContext != nil {
		t.Errorf("a service without modelCache must have no init containers, volumes or pod security context: %+v", ps)
	}
	if ps.Containers[0].VolumeMounts != nil || dep.Spec.ProgressDeadlineSeconds != nil {
		t.Error("a service without modelCache must have no mounts and no progress deadline")
	}
}

// ---- cache status -----------------------------------------------------------

func pvcWith(phase corev1.PersistentVolumeClaimPhase) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{Status: corev1.PersistentVolumeClaimStatus{Phase: phase}}
}

func preloaderPod(name string, age time.Duration, state corev1.ContainerState, last ...corev1.ContainerState) corev1.Pod {
	cs := corev1.ContainerStatus{Name: preloaderContainerName, State: state}
	if len(last) > 0 {
		cs.LastTerminationState = last[0]
	}
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.NewTime(time.Unix(1_700_000_000, 0).Add(age))},
		Status:     corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{cs}},
	}
}

func running() corev1.ContainerState {
	return corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
}

func exited(code int32, msg string) corev1.ContainerState {
	return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Message: msg, Reason: "Error"}}
}

func completed() corev1.ContainerState {
	return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"}}
}

func TestEvaluateCache(t *testing.T) {
	now := metav1.Now()
	cases := []struct {
		name       string
		pvc        *corev1.PersistentVolumeClaim
		pods       []corev1.Pod
		persistent bool
		preload    bool
		wantStatus metav1.ConditionStatus
		wantReason string
		wantInMsg  string
	}{
		{"no claim yet", nil, nil, true, true, metav1.ConditionFalse, "Empty", "not been created"},
		{"claim pending", pvcWith(corev1.ClaimPending), nil, true, true, metav1.ConditionFalse, "Empty", "bind"},
		{"claim with no phase yet", pvcWith(""), nil, true, true, metav1.ConditionFalse, "Empty", "bind"},
		{"claim lost", pvcWith(corev1.ClaimLost), nil, true, true, metav1.ConditionFalse, "Failed", "lost"},
		{"bound, no preloader (preload off)", pvcWith(corev1.ClaimBound), nil, true, false, metav1.ConditionTrue, "Provisioned", "fills it at runtime"},
		{"bound, no pods yet", pvcWith(corev1.ClaimBound), nil, true, true, metav1.ConditionFalse, "Empty", "first preloader"},

		{"preloader not started", pvcWith(corev1.ClaimBound),
			[]corev1.Pod{preloaderPod("a", 0, corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}})},
			true, true, metav1.ConditionFalse, "Empty", "pod a"},
		{"preloader running", pvcWith(corev1.ClaimBound),
			[]corev1.Pod{preloaderPod("a", 0, running())},
			true, true, metav1.ConditionFalse, "Populating", "pod a"},
		{"preloader completed", pvcWith(corev1.ClaimBound),
			[]corev1.Pod{preloaderPod("a", 0, completed())},
			true, true, metav1.ConditionTrue, "Ready", "verified by pod a"},
		{"preloader failed", pvcWith(corev1.ClaimBound),
			[]corev1.Pod{preloaderPod("a", 0, exited(1, "origin is down"))},
			true, true, metav1.ConditionFalse, "Failed", "origin is down"},
		{"preloader in crash loop", pvcWith(corev1.ClaimBound),
			[]corev1.Pod{preloaderPod("a", 0, corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}, exited(1, "disk full"))},
			true, true, metav1.ConditionFalse, "Failed", "disk full"},

		{"the newest pod decides: old one done, new one running", pvcWith(corev1.ClaimBound),
			[]corev1.Pod{preloaderPod("old", 0, completed()), preloaderPod("new", time.Minute, running())},
			true, true, metav1.ConditionFalse, "Populating", "pod new"},
		{"the newest pod decides: old one running, new one done", pvcWith(corev1.ClaimBound),
			[]corev1.Pod{preloaderPod("old", 0, running()), preloaderPod("new", time.Minute, completed())},
			true, true, metav1.ConditionTrue, "Ready", "pod new"},
		{"the newest pod decides: old one done, new one failed", pvcWith(corev1.ClaimBound),
			[]corev1.Pod{preloaderPod("old", 0, completed()), preloaderPod("new", time.Minute, exited(2, "corrupt and unreachable"))},
			true, true, metav1.ConditionFalse, "Failed", "corrupt and unreachable"},
		{"equal ages break ties by name", pvcWith(corev1.ClaimBound),
			[]corev1.Pod{preloaderPod("pod-a", 0, completed()), preloaderPod("pod-b", 0, running())},
			true, true, metav1.ConditionFalse, "Populating", "pod-b"},

		{"terminating pods are ignored", pvcWith(corev1.ClaimBound),
			[]corev1.Pod{func() corev1.Pod { p := preloaderPod("a", 0, running()); p.DeletionTimestamp = &now; return p }()},
			true, true, metav1.ConditionFalse, "Empty", "first preloader"},
		{"pods without a preloader status are ignored", pvcWith(corev1.ClaimBound),
			[]corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Name: "x"}}},
			true, true, metav1.ConditionFalse, "Empty", "first preloader"},

		{"ephemeral needs no claim", nil,
			[]corev1.Pod{preloaderPod("a", 0, completed())},
			false, true, metav1.ConditionTrue, "Ready", "pod a"},
		{"ephemeral with nothing yet", nil, nil, false, true, metav1.ConditionFalse, "Empty", "first preloader"},
		{"ephemeral without preload", nil, nil, false, false, metav1.ConditionTrue, "Provisioned", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := evaluateCache(tc.pvc, tc.pods, tc.persistent, tc.preload)
			if got.status != tc.wantStatus || got.reason != tc.wantReason {
				t.Fatalf("got %s/%s (%q), want %s/%s", got.status, got.reason, got.message, tc.wantStatus, tc.wantReason)
			}
			if !strings.Contains(got.message, tc.wantInMsg) {
				t.Errorf("message = %q, want it to contain %q", got.message, tc.wantInMsg)
			}
		})
	}
}

func TestBuildStatusAddsAndRemovesTheCacheCondition(t *testing.T) {
	isvc := cachedISVC()
	isvc.Generation = 3
	obs := observation{
		dep:  depWith(1, 1),
		pvc:  pvcWith(corev1.ClaimBound),
		pods: []corev1.Pod{preloaderPod("a", 0, completed())},
	}
	st := buildStatus(isvc.Status, isvc, obs)
	c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionModelCacheReady)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != "Ready" || c.ObservedGeneration != 3 {
		t.Fatalf("ModelCacheReady = %+v", c)
	}

	isvc.Spec.ModelCache = nil
	st = buildStatus(st, isvc, obs)
	if meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionModelCacheReady) != nil {
		t.Error("the condition must be removed once the cache is dropped from the spec")
	}
}

func TestEphemeralCacheCondition(t *testing.T) {
	isvc := cachedISVC()
	isvc.Spec.ModelCache.Persistence = v1alpha1.PersistenceEphemeral
	st := buildStatus(isvc.Status, isvc, observation{dep: depWith(1, 0), pods: []corev1.Pod{preloaderPod("a", 0, running())}})
	c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionModelCacheReady)
	if c == nil || c.Reason != "Populating" {
		t.Fatalf("ModelCacheReady = %+v, want Populating without any claim", c)
	}
}
