SHELL := /usr/bin/env bash

CLUSTER_NAME   ?= llm-platform
M4_CLUSTER_NAME ?= llm-platform-m4
NAMESPACE      ?= llm-platform
IMAGE          ?= fakebackend:dev
OPERATOR_IMAGE ?= llm-platform-operator:dev
KUBE_CONTEXT   := kind-$(CLUSTER_NAME)
PRELOADER_IMAGE ?= llm-platform-preloader:dev
MODE           ?= coldwarm
RUNS           ?= 5
RUN            ?= .

# Pinned tool versions. Bump them deliberately, together with go.mod.
CONTROLLER_RUNTIME_VERSION ?= v0.24.1
CONTROLLER_TOOLS_VERSION   ?= v0.22.0
ENVTEST_VERSION            ?= v0.24.1
# Empty means "latest available" for setup-envtest; set e.g. 1.35.0 to pin.
ENVTEST_K8S_VERSION        ?=

LOCALBIN        := $(CURDIR)/bin
CONTROLLER_GEN  := $(LOCALBIN)/controller-gen
SETUP_ENVTEST   := $(LOCALBIN)/setup-envtest
KIND_KUBECONFIG := $(LOCALBIN)/kind.kubeconfig
ENVTEST_ASSETS   = KUBEBUILDER_ASSETS="$$($(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) -p path)"

.DEFAULT_GOAL := help
.PHONY: help deps build test test-unit test-run cover vet fmt fmt-check lint check generate manifests verify-generated sync-chart-crds chart-lint m3-e2e m4-e2e \
	run-fake image cluster load-image deploy smoke undeploy install-crds uninstall-crds run-operator \
	operator-image operator-deploy operator-undeploy e2e measure-ready m7-priority m7-fairness m8-suite m8-collect m8-rollout-experiment \
	preloader-image preloader-load test-cache e2e-m2 measure-cache clean

help: ## Show this help
	@grep -E '^[a-zA-Z0-9_-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-18s %s\n", $$1, $$2}'

deps: ## First-time M1 setup: add Kubernetes dependencies at pinned versions
	go get sigs.k8s.io/controller-runtime@$(CONTROLLER_RUNTIME_VERSION)
	go mod tidy

build: ## Build binaries into ./bin
	go build -o bin/fakebackend ./cmd/fakebackend
	go build -o bin/ttftprobe ./cmd/ttftprobe
	go build -o bin/operator ./cmd/operator
	go build -o bin/preloader ./cmd/preloader

$(CONTROLLER_GEN):
	@mkdir -p $(LOCALBIN)
	GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_TOOLS_VERSION)

$(SETUP_ENVTEST):
	@mkdir -p $(LOCALBIN)
	GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-runtime/tools/setup-envtest@$(ENVTEST_VERSION)

generate: $(CONTROLLER_GEN) ## Regenerate deepcopy code from the API types
	$(CONTROLLER_GEN) object:headerFile=hack/boilerplate.go.txt paths=./api/...

manifests: $(CONTROLLER_GEN) ## Regenerate the CRD and RBAC from Go markers
	$(CONTROLLER_GEN) rbac:roleName=llm-platform-operator-role crd:allowDangerousTypes=true paths=./... output:crd:artifacts:config=config/crd/bases output:rbac:artifacts:config=config/rbac

verify-generated: generate manifests sync-chart-crds ## Fail if generated files are out of date (CI runs this)
	@git diff --exit-code -- api config/crd config/rbac charts/llm-inference-platform/crds || { echo "generated files are out of date: run 'make generate manifests' and commit"; exit 1; }

test: $(SETUP_ENVTEST) ## Run all tests, including envtest integration tests, with the race detector
	$(ENVTEST_ASSETS) go test -race -count=1 ./...

test-unit: ## Run only tests that need no cluster (integration tests are skipped)
	go test -race -count=1 ./...

test-cache: ## Run the model cache tests (no cluster needed)
	go test -race -count=1 -v ./internal/modelcache/... ./cmd/preloader/...

test-run: $(SETUP_ENVTEST) ## Run matching tests verbosely: make test-run RUN=TestAdmission
	$(ENVTEST_ASSETS) go test -count=1 -v -run '$(RUN)' ./internal/controller

cover: $(SETUP_ENVTEST) ## Test with coverage and print the total
	$(ENVTEST_ASSETS) go test -race -count=1 -coverprofile=cover.out ./api/... ./internal/...
	go tool cover -func=cover.out | tail -n 1

vet: ## Run go vet
	go vet ./...

fmt: ## Format all Go files
	gofmt -w .

fmt-check: ## Fail if any Go file is not gofmt-formatted
	@test -z "$$(gofmt -l .)" || { echo "needs gofmt:"; gofmt -l .; exit 1; }

lint: ## Run golangci-lint (must be installed)
	golangci-lint run ./...

check: fmt-check vet test ## Everything CI runs except lint and docker

run-fake: ## Run the fake backend locally on :8000
	go run ./cmd/fakebackend

image: ## Build the fake backend container image
	docker build -t $(IMAGE) .

cluster: ## Create the kind cluster (no-op if it exists)
	@if kind get clusters 2>/dev/null | grep -qx "$(CLUSTER_NAME)"; then \
		echo "cluster $(CLUSTER_NAME) already exists"; \
	else \
		kind create cluster --name $(CLUSTER_NAME) --config hack/kind-config.yaml --wait 120s; \
	fi

load-image: image ## Load the fake backend image into the kind cluster
	kind load docker-image $(IMAGE) --name $(CLUSTER_NAME)

deploy: load-image ## Deploy the standalone fake backend (M0) into the cluster
	kubectl --context $(KUBE_CONTEXT) apply -f deploy/fakebackend.yaml
	kubectl --context $(KUBE_CONTEXT) -n $(NAMESPACE) rollout restart deployment/fakebackend
	kubectl --context $(KUBE_CONTEXT) -n $(NAMESPACE) rollout status deployment/fakebackend --timeout=120s

smoke: ## Smoke-test the standalone fake backend through a port-forward (M0)
	CLUSTER_NAME=$(CLUSTER_NAME) NAMESPACE=$(NAMESPACE) ./hack/smoke.sh

undeploy: ## Remove the standalone fake backend (M0)
	kubectl --context $(KUBE_CONTEXT) delete -f deploy/fakebackend.yaml --ignore-not-found

install-crds: ## Install the InferenceService CRD into the kind cluster
	kubectl --context $(KUBE_CONTEXT) apply --server-side -f config/crd/bases

uninstall-crds: ## Remove the CRD (deletes every InferenceService!)
	kubectl --context $(KUBE_CONTEXT) delete -f config/crd/bases --ignore-not-found

run-operator: cluster install-crds ## Run the operator on this machine against the kind cluster
	@mkdir -p $(LOCALBIN)
	kind get kubeconfig --name $(CLUSTER_NAME) > $(KIND_KUBECONFIG)
	KUBECONFIG=$(KIND_KUBECONFIG) go run ./cmd/operator

operator-image: ## Build the operator container image
	docker build -f Dockerfile.operator -t $(OPERATOR_IMAGE) .

preloader-image: ## Build the model cache preloader image
	docker build -f Dockerfile.preloader -t $(PRELOADER_IMAGE) .

preloader-load: preloader-image ## Load the preloader image into the kind cluster
	kind load docker-image $(PRELOADER_IMAGE) --name $(CLUSTER_NAME)

operator-deploy: operator-image preloader-load install-crds ## Deploy the operator (and load the preloader image) into the kind cluster
	kind load docker-image $(OPERATOR_IMAGE) --name $(CLUSTER_NAME)
	kubectl --context $(KUBE_CONTEXT) apply -f config/manager/namespace.yaml
	kubectl --context $(KUBE_CONTEXT) apply -f config/rbac
	kubectl --context $(KUBE_CONTEXT) apply -f config/manager/manager.yaml
	kubectl --context $(KUBE_CONTEXT) -n llm-platform-system rollout restart deployment/llm-platform-operator
	kubectl --context $(KUBE_CONTEXT) -n llm-platform-system rollout status deployment/llm-platform-operator --timeout=120s

operator-undeploy: ## Remove the in-cluster operator
	kubectl --context $(KUBE_CONTEXT) delete -f config/manager/manager.yaml --ignore-not-found
	kubectl --context $(KUBE_CONTEXT) delete -f config/rbac --ignore-not-found

e2e: ## End-to-end check against the kind cluster (operator must be running)
	CLUSTER_NAME=$(CLUSTER_NAME) ./hack/e2e-m1.sh

measure-ready: ## Time apply -> Ready on the kind cluster: make measure-ready RUNS=5
	CLUSTER_NAME=$(CLUSTER_NAME) ./hack/measure-ready.sh $(RUNS)

e2e-m2: ## End-to-end check of the model cache (operator must be running)
	CLUSTER_NAME=$(CLUSTER_NAME) PRELOADER_IMAGE=$(PRELOADER_IMAGE) ./hack/e2e-m2.sh

measure-cache: ## Cache measurements: make measure-cache MODE=coldwarm|throughput RUNS=3
	CLUSTER_NAME=$(CLUSTER_NAME) ./hack/measure-cache.sh $(MODE) $(RUNS)

sync-chart-crds: ## Copy generated CRDs into Helm's CRD directory
	@mkdir -p charts/llm-inference-platform/crds
	cp config/crd/bases/inference.llmplatform.dev_inferenceservices.yaml charts/llm-inference-platform/crds/

chart-lint: ## Lint and render the Helm chart with default and monitoring values
	helm lint charts/llm-inference-platform
	helm template llm-platform charts/llm-inference-platform >/dev/null
	helm template llm-platform charts/llm-inference-platform --set metrics.serviceMonitor.enabled=true --set prometheusRule.enabled=true >/dev/null

m3-e2e: ## Exercise Helm install, operator readiness, metrics, and uninstall in kind
	CLUSTER_NAME=$(CLUSTER_NAME) ./hack/e2e-m3.sh

m4-e2e: ## Exercise KEDA autoscaling on a synthetic load ramp in kind
	CLUSTER_NAME=$(M4_CLUSTER_NAME) bash ./hack/e2e-m4.sh

m7-priority: ## Run the M7 priority-ordering experiment against the forwarded llm-d proxy
	bash ./hack/m7-priority.sh

m7-fairness: ## Compare equal-priority tenant service counts and client wait through llm-d
	bash ./hack/m7-fairness.sh

clean: ## Delete the kind cluster and local build output
	-kind delete cluster --name $(CLUSTER_NAME)
	rm -rf bin cover.out

.PHONY: run-gateway
run-gateway:
	go run ./cmd/gateway -config config/gateway.json

M8_RUN_DIR ?=

m8-suite: ## Run the M8 closed/open-loop streaming benchmark suite
	bash ./hack/m8-suite.sh

m8-collect: ## Capture and archive M8 benchmark evidence
	bash ./hack/m8-collect.sh "$(M8_RUN_DIR)"

m8-rollout-experiment: ## Measure inference success and failures during a Deployment rollout
	bash ./hack/m8-rollout-experiment.sh

.PHONY: m8-rollout-kind
m8-rollout-kind: ## Verify the Go gateway rollout harness without a GPU or AWS
	bash ./hack/e2e-m8-gateway-rollout.sh
