#!/usr/bin/env bash
# Run only against two fresh clusters. Keep the caller's kubeconfig untouched.
set -euo pipefail
umask 077
mode=${1:-test}
if [[ "$mode" != test && "$mode" != lab ]]; then
    echo "Usage: $0 [test|lab]" >&2
    exit 2
fi
root=$(cd "$(dirname "$0")/../.." && pwd)
for tool in kind docker kubectl helm flux python3; do command -v "$tool" >/dev/null; done
if [[ "$mode" = lab ]]; then
    python3 -c 'import sys; sys.version_info >= (3, 11) or sys.exit("make lab requires Python 3.11 or newer")'
fi
export KIND_EXPERIMENTAL_PROVIDER=docker
work=$(mktemp -d)
cd "$work"
work=$PWD
id="fpc-$(python3 -c 'import secrets; print(secrets.token_hex(5))')"
image="$id:dev"
registry=""
clusters=()
portal_pid=""
cleanup() {
    set +e
    if [[ -n "$portal_pid" ]]; then
        kill "$portal_pid" 2>/dev/null
        wait "$portal_pid" 2>/dev/null
    fi
    for cluster in "${clusters[@]}"; do
        kind delete cluster --name "$cluster" --kubeconfig "$work/cleanup"
    done
    if [[ -n "$registry" ]]; then docker rm -fv "$registry" >/dev/null; fi
    if [[ -n "${REGISTRY_WRITE:-}" ]]; then
        for build in "$work"/loaded/payments-web-"${REGISTRY_WRITE##*:}"/*; do
            if [[ -f "$build" ]]; then
                docker image rm "payments-web-${REGISTRY_WRITE##*:}:${build##*/}" >/dev/null 2>&1
            fi
        done
    fi
    docker image rm "$image" >/dev/null 2>&1
    cd "$root"
    rm -rf -- "$work"
}
trap cleanup EXIT
trap 'exit 130' INT TERM
docker build -t "$image" "$root"
for env in dev1 dev2; do
    mkdir "$env"
    export KUBECONFIG="$work/$env/config"
    kind create cluster --name "$id-$env-cluster-a" --kubeconfig "$KUBECONFIG" --wait 3m
    clusters+=("$id-$env-cluster-a")
    flux install --components=source-controller,kustomize-controller,helm-controller --timeout=5m
    for site in cluster-a cluster-b; do kubectl create namespace "$site"; done
done
# Use bridge addresses from inside the pods. Only expose the test registry on loopback.
bridge_ip() { docker inspect -f '{{(index .NetworkSettings.Networks "kind").IPAddress}}' "$1"; }
registry=$(docker run -d --network kind -p 127.0.0.1::5000 registry:2.8.3)
REGISTRY_WRITE=$(docker port "$registry" 5000/tcp)
REGISTRY_READ="$(bridge_ip "$registry"):5000"

export REGISTRY_WRITE REGISTRY_READ
export KUBECONFIG="$work/dev1/config"
kubectl -n flux-system create serviceaccount fpc
for ns in flux-system cluster-a cluster-b; do
    resources=helmreleases.helm.toolkit.fluxcd.io
    if [[ "$ns" = flux-system ]]; then
        resources=ocirepositories.source.toolkit.fluxcd.io,kustomizations.kustomize.toolkit.fluxcd.io
    fi
    kubectl -n "$ns" create role fpc --verb=get --resource="$resources"
    kubectl -n "$ns" create rolebinding fpc --role=fpc --serviceaccount=flux-system:fpc
done
server=$(bridge_ip "$id-dev1-cluster-a-control-plane")
ca=$(kubectl config view --minify --raw -o jsonpath='{.clusters[0].cluster.certificate-authority-data}')
duration=1h
if [[ "$mode" = lab ]]; then duration=12h; fi
token=$(kubectl -n flux-system create token fpc --duration="$duration")
cat >reader.yaml <<YAML
apiVersion: v1
kind: Config
current-context: dev1
contexts:
- name: dev1
  context: {cluster: dev1, user: fpc}
clusters:
- name: dev1
  cluster:
    server: https://$server:6443
    certificate-authority-data: $ca
users:
- name: fpc
  user:
    token: $token
YAML
unset token

export KUBECONFIG="$work/dev2/config"
kind load docker-image "$image" --name "$id-dev2-cluster-a"
kubectl -n flux-system create secret generic dev1-reader --from-file=kubeconfig=reader.yaml
if [[ "$mode" = lab ]]; then
    helm install fpc "$root/charts/flux-promotion-controller" -n flux-system --wait \
        --set "image.repository=$id" --set image.tag=dev --set sourceKubeconfigSecret=dev1-reader \
        --set 'helmReleaseNamespaces={cluster-a,cluster-b}' --set 'writableTargets={payments-dev2-cluster-a}'
    sa=fpc
else
    # Exercise the Kubebuilder installer. The overlay is local to the disposable lab.
    cp -R "$root/config" config
    cp -R "$root/test/e2e/overlay" overlay
    printf '\nimages:\n- name: controller\n  newName: %s\n  newTag: dev\n' "$id" >> overlay/kustomization.yaml
    kubectl apply -k overlay
    sa=flux-promotion-controller-manager
    for site in cluster-a cluster-b; do
        kubectl -n "$site" create role fpc --verb=get --resource=helmreleases.helm.toolkit.fluxcd.io
        kubectl -n "$site" create rolebinding fpc --role=fpc --serviceaccount="flux-system:$sa"
    done
    kubectl -n flux-system rollout status "deployment/$sa" --timeout=120s
fi
# Both installs limit patches to the single live target. The sibling is observable only.
can_patch() {
    kubectl -n flux-system auth can-i patch "ocirepositories.source.toolkit.fluxcd.io/$1" \
        --as="system:serviceaccount:flux-system:$sa"
}
can_patch payments-dev2-cluster-a
for denied in payments-dev2-cluster-b payments-dev2-cluster-a-candidate; do
    answer=$(can_patch "$denied" || true)
    [[ "$answer" = no ]] || { echo "Unexpected patch permission for $denied" >&2; exit 1; }
done
if [[ "$mode" = lab ]]; then
    export PYTHONPATH="$root/test/e2e"
    python3 -B - <<'PYTHON'
import scenario
scenario.bootstrap(mode="Observe")
for site in scenario.sites:
    scenario.policy("Current", site=site)
for cluster in (2, 1):
    scenario.verify(cluster, "initial")
PYTHON
    # A second terminal can use the same ephemeral lab without changing KUBECONFIG.
    {
        printf '#!/usr/bin/env bash\nset -eu\ncd %q\n' "$work"
        printf 'export REGISTRY_WRITE=%q REGISTRY_READ=%q KIND_EXPERIMENTAL_PROVIDER=docker\n' \
            "$REGISTRY_WRITE" "$REGISTRY_READ"
        printf 'exec python3 -B %q "$@"\n' "$root/test/e2e/lab.py"
    } >lab
    chmod 700 lab
    echo "From another terminal, run $work/lab status"
    python3 -B "$root/test/e2e/web.py" --host "${LAB_HOST:-127.0.0.1}" --port "${LAB_PORT:-0}" >portal.log 2>&1 &
    portal_pid=$!
    for _ in {1..60}; do
        if grep -q '^Relay Coffee' portal.log || ! kill -0 "$portal_pid" 2>/dev/null; then break; fi
        sleep 0.2
    done
    cat portal.log
    grep -q '^Relay Coffee' portal.log
    echo "Use the lab prompt below. Exiting the prompt removes both temporary clusters."
    python3 -B "$root/test/e2e/lab.py" shell
else
    python3 "$root/test/e2e/scenario.py"
fi
