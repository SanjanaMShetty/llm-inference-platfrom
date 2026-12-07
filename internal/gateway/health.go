package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"llm-platform/api/v1alpha1"
)

const kubernetesVLLMHealth = "vllm-kubernetes"

func kubernetesReader(backends []Backend) (client.Reader, error) {
	for _, b := range backends {
		if b.HealthMode == kubernetesVLLMHealth {
			return inClusterReader()
		}
	}
	return nil, nil
}

func inClusterReader() (client.Reader, error) {
	config, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("configure Kubernetes backend verification: %w", err)
	}
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	return client.New(config, client.Options{Scheme: scheme})
}

func (s *Server) checkBackend(ctx context.Context, b Backend) error {
	if b.HealthMode != kubernetesVLLMHealth {
		return s.checkIdentityHealth(ctx, b)
	}
	if err := verifyRollout(ctx, s.kube, b); err != nil {
		return err
	}
	if err := s.getHealth(ctx, b.HealthURL, "/health", nil); err != nil {
		return err
	}
	var models struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := s.getHealth(ctx, b.HealthURL, "/v1/models", &models); err != nil {
		return err
	}
	for _, model := range models.Data {
		if model.ID == b.Identity {
			return checkRouteConnectivity(ctx, b)
		}
	}
	return errors.New("vLLM does not advertise the configured model")
}

func verifyRollout(ctx context.Context, reader client.Reader, b Backend) error {
	var service v1alpha1.InferenceService
	key := client.ObjectKey{Namespace: b.HealthNamespace, Name: b.HealthService}
	if err := reader.Get(ctx, key, &service); err != nil {
		return fmt.Errorf("read InferenceService: %w", err)
	}
	if service.Spec.Backend != v1alpha1.BackendVLLM || service.Spec.Model != b.Identity ||
		strconv.FormatInt(service.Generation, 10) != b.Generation ||
		service.Status.ObservedGeneration != service.Generation {
		return errors.New("InferenceService model or generation mismatch")
	}

	level, known := serviceClassificationLevel(service.Spec.Classification)
	if !known || b.Classification > level {
		return errors.New("backend classification exceeds the InferenceService ceiling")
	}

	var deployment appsv1.Deployment
	if err := reader.Get(ctx, key, &deployment); err != nil {
		return fmt.Errorf("read model Deployment: %w", err)
	}
	owner := metav1.GetControllerOf(&deployment)
	if owner == nil || owner.UID != service.UID || owner.Kind != "InferenceService" ||
		owner.APIVersion != v1alpha1.GroupVersion.String() {
		return errors.New("model Deployment is not owned by the InferenceService")
	}
	status := deployment.Status
	if deployment.Spec.Replicas == nil || status.ObservedGeneration != deployment.Generation ||
		status.ReadyReplicas == 0 || status.UpdatedReplicas != status.Replicas ||
		status.UpdatedReplicas != *deployment.Spec.Replicas {
		return errors.New("model Deployment rollout is incomplete")
	}
	return nil
}

func serviceClassificationLevel(class v1alpha1.Classification) (level int, known bool) {
	switch class {
	case v1alpha1.ClassificationPublic:
		return classificationPublic, true
	case v1alpha1.ClassificationInternal:
		return classificationInternal, true
	case v1alpha1.ClassificationRestricted:
		return classificationRestricted, true
	default:
		return 0, false
	}
}

// The direct health endpoint verifies the model. Check the proxy is actually
// reachable too; an authenticated inference smoke test checks its routing.
func checkRouteConnectivity(ctx context.Context, b Backend) error {
	if b.URL == b.HealthURL {
		return nil
	}
	target, err := url.Parse(b.URL)
	if err != nil {
		return fmt.Errorf("parse backend route: %w", err)
	}
	port := target.Port()
	if port == "" {
		port = "80"
		if target.Scheme == "https" {
			port = "443"
		}
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(target.Hostname(), port))
	if err != nil {
		return fmt.Errorf("connect to backend route: %w", err)
	}
	return conn.Close()
}

func (s *Server) checkIdentityHealth(ctx context.Context, b Backend) error {
	var identity struct {
		Identity   string `json:"identity"`
		Generation string `json:"generation"`
	}
	if err := s.getHealth(ctx, b.URL, "/health", &identity); err != nil {
		return err
	}
	if identity.Identity != b.Identity || identity.Generation != b.Generation {
		return errors.New("backend identity or generation mismatch")
	}
	return nil
}

func (s *Server) getHealth(ctx context.Context, base, path string, result any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+path, nil)
	if err != nil {
		return err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s returned HTTP %d", path, resp.StatusCode)
	}
	if result == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(result)
}
