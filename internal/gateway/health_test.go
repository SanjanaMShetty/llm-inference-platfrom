package gateway

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"llm-platform/api/v1alpha1"
)

func TestVLLMHealthChecksModelAndRollout(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	const model = "test/model"
	for _, tc := range []struct {
		name        string
		generation  string
		deployed    int32
		advertised  string
		ceiling     int
		closedRoute bool
		wantHealthy bool
	}{
		{"native empty health response", "2", 1, model, classificationInternal, false, true},
		{"stale generation", "1", 1, model, classificationInternal, false, false},
		{"old replicas still present", "2", 0, model, classificationInternal, false, false},
		{"wrong advertised model", "2", 1, "other", classificationInternal, false, false},
		{"configuration exceeds trusted classification", "2", 1, model, classificationRestricted, false, false},
		{"inference proxy unavailable", "2", 1, model, classificationInternal, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/health":
					w.WriteHeader(http.StatusOK)
				case "/v1/models":
					_, _ = fmt.Fprintf(w, `{"data":[{"id":%q}]}`, tc.advertised)
				default:
					http.NotFound(w, r)
				}
			}))
			defer backend.Close()
			service := &v1alpha1.InferenceService{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "m8", UID: "service-uid", Generation: 2},
				Spec:       v1alpha1.InferenceServiceSpec{Backend: v1alpha1.BackendVLLM, Model: model, Classification: v1alpha1.ClassificationInternal},
				Status:     v1alpha1.InferenceServiceStatus{ObservedGeneration: 2},
			}
			deployment := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test", Namespace: "m8", Generation: 3,
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: v1alpha1.GroupVersion.String(), Kind: "InferenceService",
						Name: service.Name, UID: service.UID, Controller: ptr.To(true),
					}},
				},
				Spec:   appsv1.DeploymentSpec{Replicas: ptr.To(int32(1))},
				Status: appsv1.DeploymentStatus{ObservedGeneration: 3, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: tc.deployed},
			}
			s := &Server{client: backend.Client(), kube: fake.NewClientBuilder().WithScheme(scheme).WithObjects(service, deployment).Build()}
			b := Backend{HealthMode: kubernetesVLLMHealth, HealthNamespace: "m8", HealthService: "test",
				URL: backend.URL, HealthURL: backend.URL, Identity: model, Generation: tc.generation, Classification: tc.ceiling}
			if tc.closedRoute {
				proxy := httptest.NewServer(http.NotFoundHandler())
				proxy.Close()
				b.URL = proxy.URL
			}
			if err := s.checkBackend(context.Background(), b); (err == nil) != tc.wantHealthy {
				t.Fatalf("health error = %v, want healthy = %t", err, tc.wantHealthy)
			}
		})
	}
}

func TestReadinessRequiresFreshBackend(t *testing.T) {
	fixture := newGatewayFixture(t, []backendFixture{standardBackend()}, standardPolicies(), 20, time.Minute)
	for _, tc := range []struct {
		observed time.Time
		status   int
	}{
		{time.Now(), http.StatusOK},
		{time.Now().Add(-2 * time.Minute), http.StatusServiceUnavailable},
	} {
		fixture.server.health.set(fixture.server.cfg.Backends[0].Name, healthState{ok: true, observed: tc.observed})
		response := httptest.NewRecorder()
		fixture.server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if response.Code != tc.status {
			t.Fatalf("readiness status = %d, want %d", response.Code, tc.status)
		}
	}
}

func TestLivenessDoesNotDependOnRedis(t *testing.T) {
	fixture := newGatewayFixture(t, []backendFixture{standardBackend()}, standardPolicies(), 20, time.Minute)
	fixture.redis.Close()
	for path, status := range map[string]int{"/livez": http.StatusOK, "/readyz": http.StatusServiceUnavailable} {
		response := httptest.NewRecorder()
		fixture.server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != status {
			t.Errorf("%s = %d, want %d", path, response.Code, status)
		}
	}
}
