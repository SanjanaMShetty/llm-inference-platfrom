package controller

import (
	"fmt"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"

	"llm-platform/api/v1alpha1"
)

// Admission tests for spec.modelCache. As in TestAdmission, only the API server is
// involved: no reconciler is running.

type m = map[string]interface{}

func TestModelCacheAdmission(t *testing.T) {
	requireEnvtest(t)
	ns := newNamespace(t)

	syn := m{"synthetic": m{"size": "256Mi"}}
	withCache := func(cache m) func(m) { return func(s m) { s["modelCache"] = cache } }
	ollama := func(cache m) func(m) {
		return func(s m) {
			s["backend"] = "Ollama"
			s["modelCache"] = cache
		}
	}

	cases := []struct {
		name    string
		mutate  func(m)
		wantErr string // empty means the object must be accepted
	}{
		{name: "valid synthetic cache", mutate: withCache(m{"size": "1Gi", "source": m{"synthetic": m{"size": "256Mi", "rate": "64Mi", "files": int64(4)}}})},
		{name: "valid manifest cache", mutate: withCache(m{"size": "20Gi", "source": m{"manifestURL": "https://example.com/m.json"}})},
		{name: "valid cache without preload needs no source", mutate: withCache(m{"size": "1Gi", "preload": false})},
		{name: "valid ephemeral cache", mutate: withCache(m{"size": "1Gi", "persistence": "Ephemeral", "source": syn})},
		{name: "valid shared class with ReadWriteMany", mutate: withCache(m{"size": "1Gi", "storageClassName": "nfs", "accessMode": "ReadWriteMany", "source": syn})},
		{name: "valid Ollama with preload off", mutate: ollama(m{"size": "5Gi", "preload": false})},

		// CEL: preload needs a source.
		{name: "cel preload without a source", mutate: withCache(m{"size": "1Gi"}), wantErr: "source is required when preload is true"},
		{name: "cel preload true spelled out, no source", mutate: withCache(m{"size": "1Gi", "preload": true}), wantErr: "source is required when preload is true"},

		// CEL: a source has exactly one origin.
		{name: "cel source with both origins", mutate: withCache(m{"size": "1Gi", "source": m{"manifestURL": "https://example.com/m.json", "synthetic": m{"size": "1Gi"}}}), wantErr: "exactly one of manifestURL and synthetic"},
		{name: "cel source with no origin", mutate: withCache(m{"size": "1Gi", "source": m{}}), wantErr: "exactly one of manifestURL and synthetic"},

		// CEL: storage class and access mode belong to persistent caches only.
		{name: "cel ephemeral with a storage class", mutate: withCache(m{"size": "1Gi", "persistence": "Ephemeral", "storageClassName": "standard", "source": syn}), wantErr: "apply only to Persistent caches"},
		{name: "cel ephemeral with an access mode", mutate: withCache(m{"size": "1Gi", "persistence": "Ephemeral", "accessMode": "ReadWriteOnce", "source": syn}), wantErr: "apply only to Persistent caches"},

		// CEL: Ollama cannot be preloaded.
		{name: "cel Ollama with the default preload", mutate: ollama(m{"size": "5Gi", "source": syn}), wantErr: "Ollama pulls its own models"},

		// OpenAPI schema constraints.
		{name: "schema missing size", mutate: withCache(m{"source": syn}), wantErr: "size"},
		{name: "schema zero size", mutate: withCache(m{"size": "0Gi", "source": syn}), wantErr: "size"},
		{name: "schema decimal-suffix size", mutate: withCache(m{"size": "1GB", "source": syn}), wantErr: "size"},
		{name: "schema unknown persistence", mutate: withCache(m{"size": "1Gi", "persistence": "Memory", "source": syn}), wantErr: "persistence"},
		{name: "schema unknown verify mode", mutate: withCache(m{"size": "1Gi", "verify": "Hash", "source": syn}), wantErr: "verify"},
		{name: "schema unknown access mode", mutate: withCache(m{"size": "1Gi", "accessMode": "ReadWriteOncePod", "source": syn}), wantErr: "accessMode"},
		{name: "schema non-http manifest url", mutate: withCache(m{"size": "1Gi", "source": m{"manifestURL": "ftp://example.com/m.json"}}), wantErr: "manifestURL"},
		{name: "schema zero synthetic rate", mutate: withCache(m{"size": "1Gi", "source": m{"synthetic": m{"size": "1Gi", "rate": "0Mi"}}}), wantErr: "rate"},
		{name: "schema zero synthetic files", mutate: withCache(m{"size": "1Gi", "source": m{"synthetic": m{"size": "1Gi", "files": int64(0)}}}), wantErr: "files"},
		{name: "schema preload timeout too small", mutate: withCache(m{"size": "1Gi", "preloadTimeoutSeconds": int64(5), "source": syn}), wantErr: "preloadTimeoutSeconds"},
	}

	celNegatives, schemaNegatives := 0, 0
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := baseSpec()
			tc.mutate(spec)
			err := k8sClient.Create(bg(), rawISVC(ns, fmt.Sprintf("mc-%02d", i), spec))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected the object to be accepted, got: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected rejection containing %q, but the API server accepted the object", tc.wantErr)
			}
			if !apierrors.IsInvalid(err) {
				t.Fatalf("expected an Invalid error, got: %v", err)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not mention %q", err.Error(), tc.wantErr)
			}
			if strings.HasPrefix(tc.name, "cel") {
				celNegatives++
			} else {
				schemaNegatives++
			}
		})
	}
	t.Logf("model cache admission summary: %d CEL negative cases covering 4 of the 6 new CEL rules (the 2 immutability rules are covered by TestStorageClassAndAccessModeAreImmutable), %d schema negative cases (operator not running)", celNegatives, schemaNegatives)
}

func TestModelCacheDefaults(t *testing.T) {
	requireEnvtest(t)
	ns := newNamespace(t)
	createISVC(t, ns, "cache-defaults", func(i *v1alpha1.InferenceService) {
		i.Spec.ModelCache = &v1alpha1.ModelCacheSpec{
			Size:   "1Gi",
			Source: &v1alpha1.ModelSource{Synthetic: &v1alpha1.SyntheticSource{Size: "256Mi"}},
		}
	})
	mc := getISVC(t, keyOf(ns, "cache-defaults")).Spec.ModelCache

	if mc.Persistence != v1alpha1.PersistencePersistent {
		t.Errorf("persistence = %q, want Persistent", mc.Persistence)
	}
	if mc.Preload == nil || !*mc.Preload {
		t.Errorf("preload = %v, want true", mc.Preload)
	}
	if mc.Verify != v1alpha1.VerifySize {
		t.Errorf("verify = %q, want Size", mc.Verify)
	}
	if mc.PreloadTimeoutSeconds != 1800 {
		t.Errorf("preloadTimeoutSeconds = %d, want 1800", mc.PreloadTimeoutSeconds)
	}
	if mc.Source.Synthetic.Files != 4 {
		t.Errorf("synthetic files = %d, want 4", mc.Source.Synthetic.Files)
	}
	if mc.StorageClassName != nil || mc.AccessMode != "" {
		t.Errorf("storage class and access mode must stay unset so the operator and cluster decide: %v %q", mc.StorageClassName, mc.AccessMode)
	}
}

func TestStorageClassAndAccessModeAreImmutable(t *testing.T) {
	requireEnvtest(t)
	ns := newNamespace(t)
	key := keyOf(ns, "immutable")
	createISVC(t, ns, "immutable", func(i *v1alpha1.InferenceService) {
		i.Spec.ModelCache = &v1alpha1.ModelCacheSpec{
			Size:             "1Gi",
			StorageClassName: ptr.To("standard"),
			AccessMode:       v1alpha1.AccessModeReadWriteOnce,
			Source:           &v1alpha1.ModelSource{Synthetic: &v1alpha1.SyntheticSource{Size: "256Mi"}},
		}
	})

	update := func(mutate func(*v1alpha1.ModelCacheSpec)) error {
		isvc := getISVC(t, key)
		mutate(isvc.Spec.ModelCache)
		return k8sClient.Update(bg(), isvc)
	}

	if err := update(func(mc *v1alpha1.ModelCacheSpec) { mc.StorageClassName = ptr.To("fast") }); err == nil || !strings.Contains(err.Error(), "storageClassName is immutable") {
		t.Errorf("changing the storage class: got %v, want an immutability error", err)
	}
	if err := update(func(mc *v1alpha1.ModelCacheSpec) { mc.AccessMode = v1alpha1.AccessModeReadWriteMany }); err == nil || !strings.Contains(err.Error(), "accessMode is immutable") {
		t.Errorf("changing the access mode: got %v, want an immutability error", err)
	}

	// Everything else may change.
	for name, mutate := range map[string]func(*v1alpha1.ModelCacheSpec){
		"size":    func(mc *v1alpha1.ModelCacheSpec) { mc.Size = "2Gi" },
		"verify":  func(mc *v1alpha1.ModelCacheSpec) { mc.Verify = v1alpha1.VerifyChecksum },
		"source":  func(mc *v1alpha1.ModelCacheSpec) { mc.Source.Synthetic.Size = "512Mi" },
		"preload": func(mc *v1alpha1.ModelCacheSpec) { mc.Preload = ptr.To(false) },
	} {
		if err := update(mutate); err != nil {
			t.Errorf("changing %s must be allowed, got %v", name, err)
		}
	}
}
