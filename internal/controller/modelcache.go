package controller

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"llm-platform/api/v1alpha1"
)

const (
	cacheVolumeName        = "model-cache"
	cacheMountPath         = "/models"
	preloaderContainerName = "model-preloader"
	defaultPreloaderImage  = "llm-platform-preloader:dev"
	// cacheUID owns the cache files and is the pod's fsGroup.
	cacheUID = int64(65532)
	// progressSlackSeconds is added to the Deployment's progress deadline on top of
	// the preload timeout and the weight-load time.
	progressSlackSeconds  = int32(300)
	defaultPreloadTimeout = int32(1800)
	defaultSyntheticFiles = int32(4)
)

func modelCacheEnabled(spec *v1alpha1.InferenceServiceSpec) bool { return spec.ModelCache != nil }

// preloadEnabled is true when an init container should fill the cache. A nil
// Preload means the API default, which is true.
func preloadEnabled(spec *v1alpha1.InferenceServiceSpec) bool {
	mc := spec.ModelCache
	return mc != nil && (mc.Preload == nil || *mc.Preload)
}

// cachePersistent is true unless the cache was asked to be a per-pod emptyDir.
func cachePersistent(mc *v1alpha1.ModelCacheSpec) bool {
	return mc.Persistence != v1alpha1.PersistenceEphemeral
}

func cacheClaimName(name string) string { return name + "-model-cache" }

func preloadTimeout(mc *v1alpha1.ModelCacheSpec) int32 {
	if mc.PreloadTimeoutSeconds > 0 {
		return mc.PreloadTimeoutSeconds
	}
	return defaultPreloadTimeout
}

var slugUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// modelSlug turns a model id into a directory name: "facebook/opt-125m" becomes
// "facebook--opt-125m". It never starts with '.' or '-' and never contains '/'.
func modelSlug(model string) string {
	s := strings.ReplaceAll(model, "/", "--")
	s = slugUnsafe.ReplaceAllString(s, "-")
	s = strings.TrimLeft(s, "._-")
	if len(s) > 120 {
		s = s[:120]
	}
	if s == "" {
		return "model"
	}
	return s
}

// cacheModelDir is where the preloader puts the model inside the container.
func cacheModelDir(spec *v1alpha1.InferenceServiceSpec) string {
	return path.Join(cacheMountPath, modelSlug(spec.Model))
}

// modelRef is what the model server is told to load: the cached directory when a
// preloader fills it, otherwise the model id.
func modelRef(spec *v1alpha1.InferenceServiceSpec) string {
	if preloadEnabled(spec) {
		return cacheModelDir(spec)
	}
	return spec.Model
}

func parseBytes(field, s string) (int64, error) {
	q, err := resource.ParseQuantity(s)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", field, err)
	}
	if q.Value() <= 0 {
		return 0, fmt.Errorf("%s must be positive", field)
	}
	return q.Value(), nil
}

// buildModelCachePVC returns the desired PersistentVolumeClaim of a Persistent cache.
func buildModelCachePVC(isvc *v1alpha1.InferenceService) (*corev1.PersistentVolumeClaim, error) {
	mc := isvc.Spec.ModelCache
	size, err := resource.ParseQuantity(mc.Size)
	if err != nil {
		return nil, fmt.Errorf("modelCache.size: %w", err)
	}
	mode := corev1.ReadWriteOnce
	if mc.AccessMode == v1alpha1.AccessModeReadWriteMany {
		mode = corev1.ReadWriteMany
	}
	pvc := &corev1.PersistentVolumeClaim{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaim"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      cacheClaimName(isvc.Name),
			Namespace: isvc.Namespace,
			Labels:    objectLabels(isvc),
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{mode},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: size},
			},
		},
	}
	if mc.StorageClassName != nil {
		pvc.Spec.StorageClassName = ptr.To(*mc.StorageClassName)
	}
	return pvc, nil
}

// cacheVolume is the pod volume backing the cache.
func cacheVolume(isvc *v1alpha1.InferenceService) (corev1.Volume, error) {
	mc := isvc.Spec.ModelCache
	if cachePersistent(mc) {
		return corev1.Volume{
			Name: cacheVolumeName,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: cacheClaimName(isvc.Name)},
			},
		}, nil
	}
	size, err := resource.ParseQuantity(mc.Size)
	if err != nil {
		return corev1.Volume{}, fmt.Errorf("modelCache.size: %w", err)
	}
	return corev1.Volume{
		Name:         cacheVolumeName,
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &size}},
	}, nil
}

// preloaderContainer is the init container that fills and verifies the cache.
func preloaderContainer(isvc *v1alpha1.InferenceService, image string) (corev1.Container, error) {
	spec := &isvc.Spec
	mc := spec.ModelCache
	if mc.Source == nil {
		return corev1.Container{}, errors.New("modelCache.source is required when preload is true")
	}

	verify := "size"
	if mc.Verify == v1alpha1.VerifyChecksum {
		verify = "checksum"
	}
	args := []string{
		"fetch",
		"--root=" + cacheMountPath,
		"--model-slug=" + modelSlug(spec.Model),
		"--verify=" + verify,
		fmt.Sprintf("--timeout=%ds", preloadTimeout(mc)),
	}

	sources := 0
	if u := mc.Source.ManifestURL; u != "" {
		args = append(args, "--manifest-url="+u)
		sources++
	}
	if syn := mc.Source.Synthetic; syn != nil {
		size, err := parseBytes("modelCache.source.synthetic.size", syn.Size)
		if err != nil {
			return corev1.Container{}, err
		}
		files := syn.Files
		if files < 1 {
			files = defaultSyntheticFiles
		}
		args = append(args,
			fmt.Sprintf("--synthetic-size-bytes=%d", size),
			"--synthetic-seed="+spec.Model,
			fmt.Sprintf("--synthetic-files=%d", files))
		if syn.Rate != "" {
			rate, err := parseBytes("modelCache.source.synthetic.rate", syn.Rate)
			if err != nil {
				return corev1.Container{}, err
			}
			args = append(args, fmt.Sprintf("--synthetic-rate-bytes-per-sec=%d", rate))
		}
		sources++
	}
	if sources != 1 {
		return corev1.Container{}, errors.New("modelCache.source must set exactly one of manifestURL and synthetic")
	}

	return corev1.Container{
		Name:  preloaderContainerName,
		Image: image,
		Args:  args,
		Env: []corev1.EnvVar{{
			Name:      "POD_NAME",
			ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}},
		}},
		VolumeMounts: []corev1.VolumeMount{{Name: cacheVolumeName, MountPath: cacheMountPath}},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("100m"),
				corev1.ResourceMemory: resource.MustParse("64Mi"),
			},
			Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
		},
		// If the preloader dies without writing a termination message, Kubernetes
		// takes the tail of its log, so the reason shows up in the pod status.
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: ptr.To(false),
			ReadOnlyRootFilesystem:   ptr.To(true),
			RunAsNonRoot:             ptr.To(true),
			RunAsUser:                ptr.To(cacheUID),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
	}, nil
}
