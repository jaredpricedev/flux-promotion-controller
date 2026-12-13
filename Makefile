CHART := charts/flux-promotion-controller
.PHONY: build generate test integration lint e2e lab

build:
	go build -trimpath -o bin/flux-promotion-controller ./cmd/controller

generate:
	go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.23.0 object crd paths=./api/... output:crd:dir=$(CHART)/crds

test:
	go test ./...

integration:
	@set -eu; : "$${KUBEBUILDER_ASSETS:?set KUBEBUILDER_ASSETS to the envtest bin directory}"; \
	dir=$$(mktemp -d); trap 'rm -f "$$dir"/*.yaml; rmdir "$$dir"' EXIT; \
	for module in source-controller kustomize-controller helm-controller; do \
	  dep=github.com/fluxcd/$$module; \
	  version=$$(go list -m -f '{{.Version}}' $$dep/api); \
	  go mod download $$dep@$$version; \
	  cp "$$(go env GOMODCACHE)/$$dep@$$version/config/crd/bases/"*.yaml "$$dir/"; \
	done; \
	FLUX_CRD_DIR="$$dir" go test ./internal/controller -run '^TestKubernetesAPI$$' -count=1 -v

lint:
	go vet ./...
	helm lint $(CHART)

e2e:
	bash test/e2e/kind.sh

lab:
	bash test/e2e/kind.sh lab
