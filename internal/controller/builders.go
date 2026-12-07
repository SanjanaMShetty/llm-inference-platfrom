package controller

import (
	"fmt"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	resource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"llm-platform/api/v1alpha1"
)

const (
	// labelInstance is the ONLY label in the Deployment selector. The selector is
	// immutable, so it must never depend on anything a user can change.
	labelInstance       = "llm-platform.io/inference-service"
	labelBackend        = "llm-platform.io/backend"
	labelClassification = "llm-platform.io/classification"
	labelManagedBy      = "app.kubernetes.io/managed-by"
	managedByValue      = "llm-platform-operator"

	// containerName is constant across backends so that switching backend edits
	// the one container in place instead of adding a second one.
	containerName = "model-server"
	portName      = "http"
	servicePort   = 80
	metricsPort   = 9090

	probePeriodSeconds       = 5
	defaultWeightLoadSeconds = 300
)

func selectorLabels(name string) map[string]string {
	return map[string]string{labelInstance: name}
}

func objectLabels(isvc *v1alpha1.InferenceService) map[string]string {
	labels := selectorLabels(isvc.Name)
	labels[labelManagedBy] = managedByValue
	labels[labelBackend] = string(isvc.Spec.Backend)
	if isvc.Spec.Classification != "" {
		labels[labelClassification] = string(isvc.Spec.Classification)
	}
	return labels
}

// startupFailureThreshold sizes the startup probe so that failureThreshold x period
// covers the declared weight-load time.
func startupFailureThreshold(weightLoadSeconds int32) int32 {
	if weightLoadSeconds < 1 {
		weightLoadSeconds = defaultWeightLoadSeconds
	}
	return (weightLoadSeconds + probePeriodSeconds - 1) / probePeriodSeconds
}

// buildDeployment returns the desired Deployment.
//
// It deliberately leaves spec.replicas unset. Under server-side apply a field that
// the operator stops mentioning is removed from the object, so the operator must
// never mention replicas here. The initial count is set once, by a different field
// manager (see bootstrapReplicas), and an autoscaler owns it from then on.
func buildDeployment(isvc *v1alpha1.InferenceService) (*appsv1.Deployment, error) {
	return buildDeploymentWith(isvc, buildOptions{})
}

// buildOptions carry operator-level settings that are not part of the spec.
type buildOptions struct {
	// preloaderImage is the image of the model-cache init container.
	preloaderImage    string
	claimTemplateName string
}

func (o buildOptions) preloader() string {
	if o.preloaderImage != "" {
		return o.preloaderImage
	}
	return defaultPreloaderImage
}

// buildDeploymentWith is buildDeployment with operator-level options.
func buildDeploymentWith(isvc *v1alpha1.InferenceService, opts buildOptions) (*appsv1.Deployment, error) {
	spec := &isvc.Spec
	profile, err := profileFor(spec.Backend)
	if err != nil {
		return nil, err
	}

	var args []string
	args = append(args, profile.args(spec)...)
	args = append(args, spec.ExtraArgs...)

	health := corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
		Path: profile.healthPath,
		Port: intstr.FromString(portName),
	}}

	container := corev1.Container{
		Name:  containerName,
		Image: spec.Image,
		Args:  args,
		Env:   profile.env(spec),
		Ports: []corev1.ContainerPort{{
			Name:          portName,
			ContainerPort: profile.port,
			Protocol:      corev1.ProtocolTCP,
		}},
		// The startup probe holds off liveness and readiness while weights load.
		StartupProbe: &corev1.Probe{
			ProbeHandler:     health,
			PeriodSeconds:    probePeriodSeconds,
			TimeoutSeconds:   3,
			FailureThreshold: startupFailureThreshold(spec.WeightLoadTimeSeconds),
		},
		ReadinessProbe: &corev1.Probe{
			ProbeHandler:     health,
			PeriodSeconds:    probePeriodSeconds,
			TimeoutSeconds:   3,
			FailureThreshold: 3,
		},
		LivenessProbe: &corev1.Probe{
			ProbeHandler:     health,
			PeriodSeconds:    10,
			TimeoutSeconds:   5,
			FailureThreshold: 3,
		},
		Resources: resourceRequirements(spec),
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: ptr.To(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
	}

	podSpec := corev1.PodSpec{}
	configureAccelerator(isvc, opts.claimTemplateName, &podSpec, &container)

	var progressDeadline *int32
	if mc := spec.ModelCache; mc != nil {
		volume, err := cacheVolume(isvc)
		if err != nil {
			return nil, err
		}
		podSpec.Volumes = []corev1.Volume{volume}
		// The preloader runs as a fixed non-root user. fsGroup lets it write the
		// volume, and OnRootMismatch avoids a slow recursive chown of a large model
		// directory on every pod start.
		podSpec.SecurityContext = &corev1.PodSecurityContext{
			FSGroup:             ptr.To(cacheUID),
			FSGroupChangePolicy: ptr.To(corev1.FSGroupChangeOnRootMismatch),
		}
		// The server only reads the cache when a preloader fills it.
		container.VolumeMounts = []corev1.VolumeMount{{
			Name:      cacheVolumeName,
			MountPath: cacheMountPath,
			ReadOnly:  preloadEnabled(spec),
		}}
		if preloadEnabled(spec) {
			initContainer, err := preloaderContainer(isvc, opts.preloader())
			if err != nil {
				return nil, err
			}
			podSpec.InitContainers = []corev1.Container{initContainer}
			// A long preload must not trip the Deployment's default 10 minute
			// progress deadline and be reported as a failed rollout.
			weights := spec.WeightLoadTimeSeconds
			if weights < 1 {
				weights = defaultWeightLoadSeconds
			}
			deadline := preloadTimeout(mc) + weights + progressSlackSeconds
			progressDeadline = &deadline
		}
	}
	podSpec.Containers = []corev1.Container{container}

	labels := objectLabels(isvc)
	strategy := appsv1.DeploymentStrategy{Type: appsv1.RollingUpdateDeploymentStrategyType}
	if spec.Accelerator != nil {
		// Recreate releases device claims before scheduling replacement pods.
		strategy.Type = appsv1.RecreateDeploymentStrategyType
	}
	return &appsv1.Deployment{
		TypeMeta: metav1.TypeMeta{APIVersion: appsv1.SchemeGroupVersion.String(), Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      isvc.Name,
			Namespace: isvc.Namespace,
			Labels:    labels,
		},
		Spec: appsv1.DeploymentSpec{
			Strategy:                strategy,
			Selector:                &metav1.LabelSelector{MatchLabels: selectorLabels(isvc.Name)},
			ProgressDeadlineSeconds: progressDeadline,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       podSpec,
			},
		},
	}, nil
}

func configureAccelerator(isvc *v1alpha1.InferenceService, templateName string, podSpec *corev1.PodSpec, container *corev1.Container) {
	spec := &isvc.Spec
	if accelerator := spec.Accelerator; accelerator != nil {
		claim := corev1.PodResourceClaim{Name: "accelerator"}
		if accelerator.SharedClaimName != "" {
			claim.ResourceClaimName = ptr.To(accelerator.SharedClaimName)
		} else {
			name := templateName
			if name == "" {
				name = versionedClaimTemplateName(isvc)
			}
			claim.ResourceClaimTemplateName = ptr.To(name)
		}
		podSpec.ResourceClaims = []corev1.PodResourceClaim{claim}
		podSpec.Tolerations = append(podSpec.Tolerations, corev1.Toleration{
			Key:      "nvidia.com/gpu",
			Operator: corev1.TolerationOpEqual,
			Value:    "true",
			Effect:   corev1.TaintEffectNoSchedule,
		})
		container.Resources.Claims = []corev1.ResourceClaim{{Name: "accelerator"}}
	}
}

// buildResourceClaimTemplate creates one DRA claim per pod for a device-class request.
// Shared claims are pre-created by an administrator and do not need a template.
func buildResourceClaimTemplate(isvc *v1alpha1.InferenceService) (*resourcev1.ResourceClaimTemplate, error) {
	accelerator := isvc.Spec.Accelerator
	if accelerator == nil || accelerator.SharedClaimName != "" {
		return nil, nil
	}
	if accelerator.DeviceClassName == "" {
		return nil, fmt.Errorf("accelerator.deviceClassName is required for a per-service DRA claim")
	}
	var selectors []resourcev1.DeviceSelector
	if accelerator.MinimumMemory != "" {
		if _, err := resource.ParseQuantity(accelerator.MinimumMemory); err != nil {
			return nil, fmt.Errorf("invalid accelerator.minimumMemory %q: %w", accelerator.MinimumMemory, err)
		}
		expression := fmt.Sprintf("device.capacity[%s].memory.compareTo(quantity(%s)) >= 0", "'"+accelerator.DeviceClassName+"'", strconv.Quote(accelerator.MinimumMemory))
		selectors = append(selectors, resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: expression}})
	}
	return &resourcev1.ResourceClaimTemplate{
		TypeMeta:   metav1.TypeMeta{APIVersion: resourcev1.SchemeGroupVersion.String(), Kind: "ResourceClaimTemplate"},
		ObjectMeta: metav1.ObjectMeta{Name: versionedClaimTemplateName(isvc), Namespace: isvc.Namespace, Labels: objectLabels(isvc)},
		Spec: resourcev1.ResourceClaimTemplateSpec{Spec: resourcev1.ResourceClaimSpec{Devices: resourcev1.DeviceClaim{Requests: []resourcev1.DeviceRequest{{
			Name:    "accelerator",
			Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: accelerator.DeviceClassName, AllocationMode: resourcev1.DeviceAllocationModeExactCount, Count: 1, Selectors: selectors},
		}}}}},
	}, nil
}

func resourceRequirements(spec *v1alpha1.InferenceServiceSpec) corev1.ResourceRequirements {
	var rr corev1.ResourceRequirements
	if spec.Resources == nil {
		return rr
	}
	if q := spec.Resources.CPU; q != nil {
		rr.Requests = corev1.ResourceList{corev1.ResourceCPU: *q}
	}
	if q := spec.Resources.Memory; q != nil {
		if rr.Requests == nil {
			rr.Requests = corev1.ResourceList{}
		}
		rr.Requests[corev1.ResourceMemory] = *q
		rr.Limits = corev1.ResourceList{corev1.ResourceMemory: *q}
	}
	return rr
}

// buildService returns the desired ClusterIP Service in front of the pods.
func buildService(isvc *v1alpha1.InferenceService) *corev1.Service {
	profile, err := profileFor(isvc.Spec.Backend)
	ports := []corev1.ServicePort{{
		Name:       portName,
		Port:       servicePort,
		TargetPort: intstr.FromString(portName),
		Protocol:   corev1.ProtocolTCP,
	}}
	if err == nil && profile.metrics {
		ports = append(ports, corev1.ServicePort{
			Name:       "metrics",
			Port:       metricsPort,
			TargetPort: intstr.FromString(portName),
			Protocol:   corev1.ProtocolTCP,
		})
	}
	return &corev1.Service{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      isvc.Name,
			Namespace: isvc.Namespace,
			Labels:    objectLabels(isvc),
		},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: selectorLabels(isvc.Name),
			Ports:    ports,
		},
	}
}

// endpointFor is the in-cluster base URL of the service's OpenAI-compatible API.
func endpointFor(isvc *v1alpha1.InferenceService) string {
	return fmt.Sprintf("http://%s.%s.svc:%d", isvc.Name, isvc.Namespace, servicePort)
}

// initialReplicas is the replica count used when the Deployment is first created.
func initialReplicas(isvc *v1alpha1.InferenceService) int32 {
	if a := isvc.Spec.Autoscaling; a != nil && a.MinReplicas >= 1 {
		return a.MinReplicas
	}
	return 1
}
