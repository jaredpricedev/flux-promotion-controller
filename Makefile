SHELL := /usr/bin/env bash -o pipefail
.SHELLFLAGS := -ec
IMG ?= flux-promotion-controller:dev
CONTAINER_TOOL ?= docker
KUBECTL ?= kubectl
CHART := charts/flux-promotion-controller
LOCALBIN ?= $(CURDIR)/bin
CONTROLLER_TOOLS_VERSION ?= v0.23.0
KUSTOMIZE_VERSION ?= v5.8.1
ENVTEST_VERSION ?= v0.25.3
ENVTEST_K8S_VERSION ?= 1.37
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen-$(CONTROLLER_TOOLS_VERSION)
KUSTOMIZE ?= $(LOCALBIN)/kustomize-$(KUSTOMIZE_VERSION)
ENVTEST ?= $(LOCALBIN)/setup-envtest-$(ENVTEST_VERSION)

.PHONY: verify-scaffold all help manifests generate fmt vet lint test integration test-e2e e2e lab build run docker-build docker-push build-installer install uninstall deploy undeploy controller-gen kustomize envtest setup-envtest
all: build

help: ## List targets.
	@awk 'BEGIN { FS = ":.*##" } /^[a-zA-Z0-9_-]+:.*##/ {printf "  %-18s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

manifests: controller-gen ## Generate the namespaced manager role and both sets of CRDs.
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases
	rm -rf $(CHART)/crds && mkdir -p $(CHART)/crds
	cp config/crd/bases/*.yaml $(CHART)/crds/

generate: controller-gen ## Generate DeepCopy implementations.
	$(CONTROLLER_GEN) object:headerFile=hack/boilerplate.go.txt paths="./api/..."

fmt: ## Format Go code.
	go fmt ./...

vet: ## Check Go code.
	go vet ./...

lint: vet ## Check the Go code and Helm chart.
	helm lint $(CHART)
	diff -ru config/crd/bases $(CHART)/crds

test: manifests generate vet ## Run controller tests.
	go test ./...

integration: manifests generate ## Test the API against envtest, optionally with KUBEBUILDER_ASSETS.
	@set -eu; export KUBEBUILDER_ASSETS="$${KUBEBUILDER_ASSETS:-$$($(MAKE) -s --no-print-directory setup-envtest)}"; \
	dir=$$(mktemp -d); trap 'rm -f "$$dir"/*.yaml; rmdir "$$dir"' EXIT; \
	for module in source-controller kustomize-controller helm-controller; do \
	  dep=github.com/fluxcd/$$module; \
	  version=$$(go list -m -f '{{.Version}}' $$dep/api); \
	  go mod download $$dep@$$version; \
	  cp "$$(go env GOMODCACHE)/$$dep@$$version/config/crd/bases/"*.yaml "$$dir/"; \
	done; \
	FLUX_CRD_DIR="$$dir" go test ./internal/controller -run '^TestKubernetesAPI$$' -count=1 -v

test-e2e: e2e ## Run the two-cluster Flux test.

e2e: ## Test promotion, rollback and isolation on kind.
	bash test/e2e/kind.sh

lab: ## Start the interactive kind lab.
	bash test/e2e/kind.sh lab

build: manifests generate vet ## Build the controller manager.
	go build -trimpath -o bin/manager ./cmd

run: manifests generate ## Run using the current kubeconfig.
	go run ./cmd $(ARGS)

docker-build: ## Build the manager container.
	$(CONTAINER_TOOL) build -t $(IMG) .

docker-push: ## Push the manager image to its configured registry.
	$(CONTAINER_TOOL) push $(IMG)

build-installer: manifests kustomize ## Render the complete installer with IMG.
	@mkdir -p dist
	@dir=$$(mktemp -d); trap 'rm -rf -- "$$dir"' EXIT; \
	cp -R config "$$dir/"; \
	(cd "$$dir/config/default" && "$(KUSTOMIZE)" edit set image "controller=$(IMG)"); \
	$(KUSTOMIZE) build "$$dir/config/default" >dist/install.yaml

install: manifests ## Install only the CRDs.
	$(KUBECTL) apply -k config/crd

uninstall: ## Delete the CRDs and their instances.
	$(KUBECTL) delete --ignore-not-found -k config/crd

deploy: build-installer ## Deploy to the existing flux-system namespace.
	$(KUBECTL) apply -f dist/install.yaml

undeploy: ## Remove the manager and RBAC, retaining CRDs and history.
	$(KUBECTL) delete --ignore-not-found -k config/runtime

controller-gen: $(CONTROLLER_GEN)
kustomize: $(KUSTOMIZE)
envtest: $(ENVTEST)

setup-envtest: envtest ## Print the installed envtest assets directory.
	@"$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path

$(CONTROLLER_GEN):
	@GOBIN="$(LOCALBIN)" go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_TOOLS_VERSION)
	@mv "$(LOCALBIN)/controller-gen" "$@"

$(KUSTOMIZE):
	@GOBIN="$(LOCALBIN)" go install sigs.k8s.io/kustomize/kustomize/v5@$(KUSTOMIZE_VERSION)
	@mv "$(LOCALBIN)/kustomize" "$@"

$(ENVTEST):
	@GOBIN="$(LOCALBIN)" go install sigs.k8s.io/controller-runtime/tools/setup-envtest@$(ENVTEST_VERSION)
	@mv "$(LOCALBIN)/setup-envtest" "$@"

verify-scaffold: controller-gen kustomize ## Exercise kubebuilder create api in a disposable project copy.
	CONTROLLER_GEN="$(CONTROLLER_GEN)" KUSTOMIZE="$(KUSTOMIZE)" bash hack/verify-scaffold.sh
