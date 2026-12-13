#!/usr/bin/env bash
# Run only against two fresh clusters. Keep the caller's kubeconfig untouched.
set -euo pipefail
umask 077
root=$(cd "$(dirname "$0")/../.." && pwd)
for tool in kind docker kubectl helm flux python3; do command -v "$tool" >/dev/null; done
export KIND_EXPERIMENTAL_PROVIDER=docker
work=$(mktemp -d)
cd "$work"
work=$PWD
id="fpc-$(python3 -c 'import secrets; print(secrets.token_hex(5))')"
image="$id:dev"
registry=""
clusters=()
cleanup() {
    set +e
    for cluster in "${clusters[@]}"; do
        kind delete cluster --name "$cluster" --kubeconfig "$work/cleanup"
    done
    if [[ -n "$registry" ]]; then docker rm -fv "$registry" >/dev/null; fi
    docker image rm "$image" >/dev/null 2>&1
    cd "$root"
    rm -rf -- "$work"
}
trap cleanup EXIT
trap 'exit 130' INT TERM
docker build -t "$image" "$root"
for env in dev2 dev1; do
    mkdir "$env"
    export KUBECONFIG="$work/$env/config"
    kind create cluster --name "$id-$env" --kubeconfig "$KUBECONFIG" --wait 3m
    clusters+=("$id-$env")
    flux install --components=source-controller,kustomize-controller,helm-controller --timeout=5m
    for region in east west; do kubectl create namespace "cluster-$region"; done
done
# Use bridge addresses from inside the pods. Only expose the test registry on loopback.
bridge_ip() { docker inspect -f '{{(index .NetworkSettings.Networks "kind").IPAddress}}' "$1"; }
registry=$(docker run -d --network kind -p 127.0.0.1::5000 registry:2.8.3)
REGISTRY_WRITE=$(docker port "$registry" 5000/tcp)
REGISTRY_READ="$(bridge_ip "$registry"):5000"

export REGISTRY_WRITE REGISTRY_READ
export KUBECONFIG="$work/dev2/config"
kubectl -n flux-system create serviceaccount fpc
for ns in flux-system cluster-east cluster-west; do
    resources=helmreleases.helm.toolkit.fluxcd.io
    if [[ "$ns" = flux-system ]]; then
        resources=ocirepositories.source.toolkit.fluxcd.io,kustomizations.kustomize.toolkit.fluxcd.io
    fi
    kubectl -n "$ns" create role fpc --verb=get --resource="$resources"
    kubectl -n "$ns" create rolebinding fpc --role=fpc --serviceaccount=flux-system:fpc
done
server=$(bridge_ip "$id-dev2-control-plane")
ca=$(kubectl config view --minify --raw -o jsonpath='{.clusters[0].cluster.certificate-authority-data}')
token=$(kubectl -n flux-system create token fpc --duration=1h)
cat >reader.yaml <<YAML
apiVersion: v1
kind: Config
current-context: dev2
contexts:
- name: dev2
  context: {cluster: dev2, user: fpc}
clusters:
- name: dev2
  cluster:
    server: https://$server:6443
    certificate-authority-data: $ca
users:
- name: fpc
  user:
    token: $token
YAML
unset token

export KUBECONFIG="$work/dev1/config"
kind load docker-image "$image" --name "$id-dev1"
kubectl -n flux-system create secret generic dev2-reader --from-file=kubeconfig=reader.yaml
helm install fpc "$root/charts/flux-promotion-controller" -n flux-system --wait \
    --set "image.repository=$id" --set image.tag=dev --set sourceKubeconfigSecret=dev2-reader \
    --set 'helmReleaseNamespaces={cluster-east,cluster-west}' --set 'writableTargets={payments-2.0.0-dev1}'
python3 "$root/test/e2e/scenario.py"
