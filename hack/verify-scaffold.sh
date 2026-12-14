#!/usr/bin/env bash
# Ensure the CLI can extend the repo, including scheme, manager and RBAC insertions.
set -euo pipefail
command -v kubebuilder >/dev/null || { echo "Install Kubebuilder 4.16.0 first" >&2; exit 1; }
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT
cp -R api charts cmd config hack internal go.mod go.sum Makefile PROJECT "$scratch/"
cd "$scratch"
kubebuilder create api --group promotion --version v1alpha1 --kind ScaffoldCheck \
    --resource=true --controller=true --make=false
make generate manifests
go build -buildvcs=false ./...
go test -buildvcs=false -run '^$' ./...
"$KUSTOMIZE" build config/default > install.yaml
grep -q 'name: scaffoldchecks.promotion.jaredpricedev.io' install.yaml
