package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Backend selects the model server implementation.
type Backend string

const (
	// BackendVLLM runs vLLM. It is the only GPU-capable backend.
	BackendVLLM Backend = "vLLM"
	// BackendOllama runs Ollama on CPU, for laptop demos.
	BackendOllama Backend = "Ollama"
	// BackendFake runs this repo's fake OpenAI-compatible server (see cmd/fakebackend).
	BackendFake Backend = "fake"
)

// Classification is the sensitivity of the data a service may handle.
type Classification string

const (
	ClassificationPublic     Classification = "Public"
	ClassificationInternal   Classification = "Internal"
	ClassificationRestricted Classification = "Restricted"
)

// Phase is a coarse summary of what the cluster is actually doing for a service.
type Phase string

const (
	// PhasePending: the operator has not created the Deployment yet.
	PhasePending Phase = "Pending"
	// PhaseLoading: pods exist or are starting; none is ready yet.
	PhaseLoading Phase = "Loading"
	// PhaseReady: at least one replica is ready and no pod reports a problem.
	PhaseReady Phase = "Ready"
	// PhaseDegraded: at least one replica is ready, but some pod reports a problem.
	PhaseDegraded Phase = "Degraded"
	// PhaseFailing: no replica is ready and pods report a failure (crash loop, image pull, ...).
	PhaseFailing Phase = "Failing"
	// PhaseUnschedulable: no replica is ready and the scheduler cannot place a pod.
	PhaseUnschedulable Phase = "Unschedulable"
)

// Condition types reported in status.conditions.
const (
	// ConditionReady is True only when the phase is Ready.
	ConditionReady = "Ready"
	// ConditionAvailable is True when at least one replica is ready to serve.
	ConditionAvailable = "Available"
	// ConditionReconciled is True when the operator last applied its desired state successfully.
	ConditionReconciled = "Reconciled"
	// ConditionAcceleratorApplied reports whether the accelerator configuration took effect.
	ConditionAcceleratorApplied = "AcceleratorApplied"
	// ConditionModelCacheReady reports the state of the model weight cache:
	// Empty, Populating, Ready, Failed, or Provisioned (no preload).
	ConditionModelCacheReady = "ModelCacheReady"
	// ConditionAutoscaling reports whether KEDA accepted and can run the scaler.
	ConditionAutoscaling = "Autoscaling"
	// ConditionPriorityApplied reports whether the router can read the service's priority objective.
	ConditionPriorityApplied = "PriorityApplied"
)

// InferenceServiceSpec is the desired state of a served model.
//
// +kubebuilder:validation:XValidation:rule="self.classification != 'Restricted' || self.backend == 'vLLM'",message="Restricted data requires a GPU-capable backend (vLLM); Ollama and fake are CPU-only"
// +kubebuilder:validation:XValidation:rule="self.classification != 'Restricted' || (has(self.accelerator) && has(self.accelerator.deviceClassName) && !has(self.accelerator.sharedClaimName))",message="Restricted data requires a per-service accelerator.deviceClassName; shared claims are not allowed"
// +kubebuilder:validation:XValidation:rule="self.backend != 'Ollama' || !has(self.modelCache) || !self.modelCache.preload",message="Ollama pulls its own models; set modelCache.preload to false"
type InferenceServiceSpec struct {
	// Model identifies the model to serve: a Hugging Face repo id for vLLM,
	// a model tag for Ollama, or any label for the fake backend.
	//
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Model string `json:"model"`

	// Backend selects the model server implementation.
	//
	// +kubebuilder:validation:Enum=vLLM;Ollama;fake
	Backend Backend `json:"backend"`

	// Priority is the request service objective for llm-d flow control. Higher
	// numbers are served before lower numbers when the pool is saturated. The
	// router treats an unset priority as zero.
	// +kubebuilder:validation:Minimum=-1000
	// +kubebuilder:validation:Maximum=1000
	// +optional
	Priority *int32 `json:"priority,omitempty"`

	// Image is the container image of the model server. It is required and has no
	// default so that no image tag is ever chosen on your behalf.
	//
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Image string `json:"image"`

	// Classification is the highest data sensitivity this service may handle.
	//
	// +kubebuilder:validation:Enum=Public;Internal;Restricted
	// +kubebuilder:default=Internal
	// +optional
	Classification Classification `json:"classification,omitempty"`

	// ExtraArgs are appended to the model server's arguments.
	//
	// +kubebuilder:validation:MaxItems=32
	// +optional
	ExtraArgs []string `json:"extraArgs,omitempty"`

	// Resources are CPU and memory hints for the model server container.
	//
	// +optional
	Resources *ResourceHints `json:"resources,omitempty"`

	// Autoscaling bounds the replica count. The operator uses minReplicas as the
	// initial replica count only; afterwards an autoscaler owns spec.replicas.
	//
	// +kubebuilder:default={minReplicas:1,maxReplicas:1}
	// +optional
	Autoscaling *AutoscalingSpec `json:"autoscaling,omitempty"`

	// Accelerator describes the GPU request. It is validated now and acted on by
	// the DRA milestone; until then the operator reports AcceleratorApplied=False.
	//
	// +optional
	Accelerator *AcceleratorSpec `json:"accelerator,omitempty"`

	// ModelCache stores model weights on a volume shared by all replicas, so that
	// only the first replica downloads them. Omit it to leave weights to the model
	// server, which then fetches them on every pod start.
	//
	// +optional
	ModelCache *ModelCacheSpec `json:"modelCache,omitempty"`

	// WeightLoadTimeSeconds is how long the model server may take to load weights
	// before it can pass its health check. It sizes the startup probe.
	//
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3600
	// +kubebuilder:default=300
	// +optional
	WeightLoadTimeSeconds int32 `json:"weightLoadTimeSeconds,omitempty"`

	// CostPerHour is the cost of one replica per hour (for example "2.50"). It is
	// stored for the gateway's cost ledger and not used by the operator.
	//
	// +optional
	CostPerHour *resource.Quantity `json:"costPerHour,omitempty"`
}

// ResourceHints are container resource requests.
type ResourceHints struct {
	// CPU is the CPU request.
	// +optional
	CPU *resource.Quantity `json:"cpu,omitempty"`
	// Memory is the memory request; it is also used as the memory limit.
	// +optional
	Memory *resource.Quantity `json:"memory,omitempty"`
}

// AutoscalingSpec bounds the replica count.
//
// +kubebuilder:validation:XValidation:rule="self.maxReplicas >= self.minReplicas",message="maxReplicas must be greater than or equal to minReplicas"
type AutoscalingSpec struct {
	// MinReplicas is the lower bound, and the initial replica count.
	//
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	// +optional
	MinReplicas int32 `json:"minReplicas,omitempty"`

	// MaxReplicas is the upper bound.
	//
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	// +optional
	MaxReplicas int32 `json:"maxReplicas,omitempty"`

	// PrometheusAddress is the HTTPS URL used by KEDA's Prometheus scaler.
	// It defaults to the in-cluster Prometheus service. The endpoint must expose
	// the service's vLLM metric series and present a certificate trusted by KEDA.
	//
	// +kubebuilder:validation:Pattern=`^https://[^\s]+$`
	// +kubebuilder:default="https://prometheus-operated.monitoring.svc:9090"
	// +optional
	PrometheusAddress string `json:"prometheusAddress,omitempty"`

	// PrometheusTriggerAuthentication references a same-namespace KEDA
	// TriggerAuthentication that supplies the Prometheus CA certificate and TLS
	// client certificate/key. Omit it when KEDA trusts Prometheus through system roots.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +optional
	PrometheusTriggerAuthentication string `json:"prometheusTriggerAuthentication,omitempty"`

	// QueueTargetAverage is the desired number of waiting requests per replica.
	// The KEDA trigger uses AverageValue so HPA divides the total queue by this target.
	//
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	// +optional
	QueueTargetAverage int32 `json:"queueTargetAverage,omitempty"`

	// KVCacheTarget is the fraction of KV cache usage that triggers scale-up (0..1).
	//
	// +kubebuilder:validation:Minimum=0.05
	// +kubebuilder:validation:Maximum=0.99
	// +kubebuilder:default=0.8
	// +optional
	KVCacheTarget float64 `json:"kvCacheTarget,omitempty"`

	// TTFTTargetSeconds is the p95 time-to-first-token scale-up target in seconds.
	//
	// +kubebuilder:validation:Minimum=0.05
	// +kubebuilder:validation:Maximum=60
	// +kubebuilder:default=2
	// +optional
	TTFTTargetSeconds float64 `json:"ttftTargetSeconds,omitempty"`
}

// AcceleratorSpec describes how a service obtains GPUs.
//
// +kubebuilder:validation:XValidation:rule="!(has(self.deviceClassName) && has(self.sharedClaimName))",message="deviceClassName and sharedClaimName are mutually exclusive"
type AcceleratorSpec struct {
	// DeviceClassName requests devices of this class through a per-service claim.
	//
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	DeviceClassName string `json:"deviceClassName,omitempty"`

	// MinimumMemory is the minimum device memory capacity required by this service,
	// for example "24Gi". It is evaluated by the DRA scheduler against the
	// capacity advertised by the selected driver.
	//
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]*(Ki|Mi|Gi|Ti)$`
	// +optional
	MinimumMemory string `json:"minimumMemory,omitempty"`

	// SharedClaimName references a pre-created claim shared between services.
	//
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	SharedClaimName string `json:"sharedClaimName,omitempty"`
}

// Persistence selects where the model cache lives.
type Persistence string

const (
	// PersistencePersistent stores the cache on a PersistentVolumeClaim shared by
	// all replicas. It survives pod restarts and is the point of the feature.
	PersistencePersistent Persistence = "Persistent"
	// PersistenceEphemeral stores the cache in a per-pod emptyDir, so every pod
	// downloads the weights itself. It exists as the "no shared cache" baseline for
	// measurements and for clusters without volume support.
	PersistenceEphemeral Persistence = "Ephemeral"
)

// AccessMode is the access mode of a persistent cache volume.
type AccessMode string

const (
	// AccessModeReadWriteOnce can be mounted by pods on a single node. Replicas on
	// that node share it; replicas on other nodes cannot start.
	AccessModeReadWriteOnce AccessMode = "ReadWriteOnce"
	// AccessModeReadWriteMany can be mounted by pods on many nodes. It needs a
	// storage class that supports it, such as NFS or a cloud file service.
	AccessModeReadWriteMany AccessMode = "ReadWriteMany"
)

// VerifyMode is how thoroughly an existing cache is checked each time a pod starts.
type VerifyMode string

const (
	// VerifySize checks that every file exists with the expected size. It is fast
	// but cannot see flipped bytes.
	VerifySize VerifyMode = "Size"
	// VerifyChecksum re-hashes every file on every pod start. It catches any
	// corruption but reads the whole model each time.
	VerifyChecksum VerifyMode = "Checksum"
)

// ModelCacheSpec describes the weight cache.
//
// +kubebuilder:validation:XValidation:rule="!self.preload || has(self.source)",message="source is required when preload is true"
// +kubebuilder:validation:XValidation:rule="self.persistence == 'Persistent' || !(has(self.storageClassName) || has(self.accessMode))",message="storageClassName and accessMode apply only to Persistent caches"
type ModelCacheSpec struct {
	// Size is the capacity of the cache volume: a whole number with a binary
	// suffix, for example 20Gi. For an Ephemeral cache it is the emptyDir size limit.
	//
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]*(Ki|Mi|Gi|Ti)$`
	Size string `json:"size"`

	// Persistence selects a shared PersistentVolumeClaim or a per-pod emptyDir.
	//
	// +kubebuilder:validation:Enum=Persistent;Ephemeral
	// +kubebuilder:default=Persistent
	// +optional
	Persistence Persistence `json:"persistence,omitempty"`

	// StorageClassName selects the storage class of a Persistent cache. Omit it to
	// use the cluster default.
	//
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="storageClassName is immutable"
	// +optional
	StorageClassName *string `json:"storageClassName,omitempty"`

	// AccessMode of a Persistent cache. Defaults to ReadWriteOnce, which works with
	// a single-node setup such as kind. Use ReadWriteMany when replicas can land on
	// several nodes.
	//
	// +kubebuilder:validation:Enum=ReadWriteOnce;ReadWriteMany
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="accessMode is immutable"
	// +optional
	AccessMode AccessMode `json:"accessMode,omitempty"`

	// Preload runs an init container that downloads and verifies the weights before
	// the model server starts. When false, the volume is only mounted and the model
	// server fills it itself.
	//
	// +kubebuilder:default=true
	// +optional
	Preload *bool `json:"preload,omitempty"`

	// Source says where the weights come from. Required when preload is true.
	//
	// +optional
	Source *ModelSource `json:"source,omitempty"`

	// Verify is how an existing cache is checked on every pod start.
	//
	// +kubebuilder:validation:Enum=Size;Checksum
	// +kubebuilder:default=Size
	// +optional
	Verify VerifyMode `json:"verify,omitempty"`

	// PreloadTimeoutSeconds bounds one preload, including waiting for another pod
	// that is already downloading. It also sizes the Deployment's progress deadline.
	//
	// +kubebuilder:validation:Minimum=10
	// +kubebuilder:validation:Maximum=86400
	// +kubebuilder:default=1800
	// +optional
	PreloadTimeoutSeconds int32 `json:"preloadTimeoutSeconds,omitempty"`
}

// ModelSource is where weights are fetched from. Set exactly one field.
//
// +kubebuilder:validation:XValidation:rule="has(self.manifestURL) != has(self.synthetic)",message="set exactly one of manifestURL and synthetic"
type ModelSource struct {
	// ManifestURL is an http or https URL of a JSON manifest listing each file with
	// its size, sha256 and download URL. Version the URL when you publish new weights.
	//
	// +kubebuilder:validation:Pattern=`^https?://[^\s]+$`
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	ManifestURL string `json:"manifestURL,omitempty"`

	// Synthetic generates deterministic data with no network, optionally throttled.
	// It is for testing and measuring the cache, not for real models.
	//
	// +optional
	Synthetic *SyntheticSource `json:"synthetic,omitempty"`
}

// SyntheticSource describes generated model data.
type SyntheticSource struct {
	// Size is the total size, for example 256Mi.
	//
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]*(Ki|Mi|Gi|Ti)$`
	Size string `json:"size"`

	// Rate throttles each pod's download to this many bytes per second, for example
	// 64Mi. Omit it for an unthrottled source.
	//
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]*(Ki|Mi|Gi)$`
	// +optional
	Rate string `json:"rate,omitempty"`

	// Files is how many files the data is split across.
	//
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=64
	// +kubebuilder:default=4
	// +optional
	Files int32 `json:"files,omitempty"`
}

// AllocatedDevice reports one device allocated to one pod by the DRA scheduler.
type AllocatedDevice struct {
	PodName   string `json:"podName"`
	ClaimName string `json:"claimName"`
	Driver    string `json:"driver"`
	Pool      string `json:"pool"`
	Device    string `json:"device"`
	Node      string `json:"node"`
}

// InferenceServiceStatus reports what the cluster is actually doing.
type InferenceServiceStatus struct {
	// Phase summarizes the observed state.
	//
	// +kubebuilder:validation:Enum=Pending;Loading;Ready;Degraded;Failing;Unschedulable
	// +optional
	Phase Phase `json:"phase,omitempty"`

	// ObservedGeneration is the spec generation the operator last applied.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Replicas is the replica count currently set on the Deployment.
	// +optional
	Replicas int32 `json:"replicas,omitempty"`

	// ReadyReplicas is the number of replicas passing their readiness probe.
	// +optional
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`

	// AllocatedDevices lists the DRA devices assigned to the service pods.
	// It is empty until claims have been allocated by the scheduler.
	// +optional
	AllocatedDevices []AllocatedDevice `json:"allocatedDevices,omitempty"`

	// Endpoint is the in-cluster base URL of the OpenAI-compatible API.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// Conditions carry the detail behind the phase, including the scheduler's or
	// kubelet's reason when something is wrong.
	//
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// InferenceService declares one served model and the machinery around it.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=llmsvc
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.readyReplicas`
// +kubebuilder:printcolumn:name="Cache",type=string,JSONPath=`.status.conditions[?(@.type=="ModelCacheReady")].reason`
// +kubebuilder:printcolumn:name="Backend",type=string,JSONPath=`.spec.backend`
// +kubebuilder:printcolumn:name="Model",type=string,JSONPath=`.spec.model`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="metadata.name must be a DNS label (lowercase letters, digits and '-', at most 63 characters) because it also names the Service"
type InferenceService struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   InferenceServiceSpec   `json:"spec"`
	Status InferenceServiceStatus `json:"status,omitempty"`
}

// InferenceServiceList is a list of InferenceService.
//
// +kubebuilder:object:root=true
type InferenceServiceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []InferenceService `json:"items"`
}
