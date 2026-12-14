# flux-promotion-controller

A standalone Kubernetes controller for promoting **independently built OCI artifacts** between paired Flux clusters. Run it on the primary management cluster. It watches the backup through a read-only kubeconfig and changes one field on an enrolled primary `OCIRepository` — `spec.ref.digest`.

**Alpha.** This first version covers one backup and one primary per installation. The default policy observes only. The Helm chart grants no OCI write access by default.

## How it works

For a promotion within the development environment, pair `dev1/cluster-a` with `dev2/cluster-a`. Dev1 is the read-only source. The controller runs on dev2 and writes only the enrolled target. CI builds payments twice from the same commit and can bake different configuration into each bundle.

To promote cluster-b independently, give it a separate policy, source, candidate and live pin. Every Kustomization consuming one live source moves when its pin changes. Removing a consumer from the health checks does not isolate it.

```text
                   Git commit 9a42…
                  /                \
         dev1 build A            dev2 build B
              |                       |
       backup source          candidate source     live source
       follows dev1 tag       follows dev2 tag     pinned to old digest
              |                       |                  |
       Flux consumers                 |                  |
       healthy for 30m   ──► match revision ──► pin B ──► verify
                                                         |
                                             timeout ──► restore old pin
```

The **candidate** is a second, unconsumed Flux source on the primary. Flux handles registry credentials, custom CAs and artifact metadata. This costs one additional artifact fetch and cache per application. Keep all Kustomizations and HelmReleases pointed at the **live** source. The promotion controller never suspends sources, retags images or pushes to Git.

Flux reports the upstream manifest digest in [`status.artifact.revision`](https://fluxcd.io/flux/components/source/ocirepositories/#artifact). The separate `status.artifact.digest` hashes Flux's local archive. The controller pins the primary manifest digest even if CI overwrites the tag again.

## Configure your own pair

For a disposable environment, start with [the two-cluster lab](test/e2e/LAB.md). For an existing pair, start with one application. See [the example policy and candidate](examples/payments.yaml) and [Helm values](examples/values.yaml). All names, registry URLs and credentials in these examples are placeholders.

### 1. Check the inputs

- Use Flux `OCIRepository/v1`, `Kustomization/v1` and `HelmRelease/v2`. Use the same source namespace on both clusters. The policy, candidate and live source share that namespace on the primary.
- Both builds must publish an identical `org.opencontainers.image.revision` manifest annotation containing a full Git SHA. A plain lowercase SHA, `sha1:<40 hex>`, `sha256:<64 hex>` or a ref-prefixed form like `main@sha1:<40 hex>` works. A short SHA, missing annotation or mismatch stops promotion. Use trusted builds and configure Flux signature verification as appropriate. A shared commit alone does not guarantee identical inputs.
- Keep the current and previous manifests available **by digest**, including after their tags move. Confirm the registry retention policy before enabling writes.
- List **every required consumer** in the policy. Both lists refer to Kustomizations in the source namespace. The controller checks each Kustomization's applied revision, current generation and Ready condition, then every HelmRelease in its local inventory. When there are no HelmReleases, the Kustomization must have `spec.wait: true` and a nonempty inventory. A HelmRelease may deploy remotely via `spec.kubeConfig`. The Kustomization itself must apply its inventory locally.

Inspect the backup and candidate sources with the appropriate context. Look for artifact revisions with different digests and matching Git annotations.

```sh
kubectl -n flux-system get ocirepository payments-dev1-cluster-a --context dev1 \
  -o jsonpath='{.status.artifact.revision}{" "}{.status.artifact.metadata.org\.opencontainers\.image\.revision}{"\n"}'
```

### 2. Enroll a pinned live source

**Bootstrap with a known-good primary digest before the first reconciliation.** This controller cannot protect an initially unpinned source. For an existing app, confirm the deployed digest and set the pin before retiring a previous gate. Disable any other promotion writer for this source.

The live source must have the policy's name and the annotation below. For a new lab source, use `kubectl create` with the complete resource including the initial pin. This excerpt shows the relevant fields.

```yaml
metadata:
  name: payments-dev2-cluster-a
  namespace: flux-system
  annotations:
    promotion.jaredpricedev.io/managed: "true"
spec:
  url: oci://registry.example.com/payments
  ref:
    tag: dev2-cluster-a
    digest: "sha256:<known-good-primary-manifest-digest>"
```

Keep the live digest out of ongoing GitOps field ownership. The controller refuses suspended, unpinned or unmarked targets and detects conflicting server-side apply ownership of the digest. Plan for recreation of the live source with a safe pin. The candidate must follow the same URL and primary tag with no digest or semver range.

### 3. Install in observation mode

Build the image and make it available to the target cluster. This repository does not publish images automatically.

```sh
docker build -t registry.example.com/platform/flux-promotion-controller:dev .
```

For two clusters, give the backup reader only `get` on the required OCIRepositories, Kustomizations and inventory HelmReleases in their respective namespaces. Mount a trusted self-contained kubeconfig. Use embedded CA and credentials, and restart the controller after rotating the Secret. Omit `sourceKubeconfigSecret` for a single-cluster lab with separate sources.

```sh
kubectl --context dev2 -n flux-system create secret generic dev1-reader \
  --from-file=kubeconfig=/path/to/dev1-readonly.kubeconfig
helm upgrade --install fpc ./charts/flux-promotion-controller \
  --kube-context dev2 -n flux-system -f examples/values.yaml
kubectl --context dev2 apply -f examples/payments.yaml
kubectl --context dev2 -n flux-system get promotionpolicies -w
```

Adapt the examples first. The release namespace determines which policies the controller watches. `helmReleaseNamespaces` grants read access to local HelmReleases in additional namespaces. No application Secret reads are required. Run one installation per namespace. Replicas use a Kubernetes Lease for leader election.

### 4. Review and enable one application

```sh
kubectl --context dev2 -n flux-system describe promotionpolicy payments-dev2-cluster-a
kubectl --context dev2 -n flux-system get promotions
```

`Current` means the live source already has the candidate digest. A new matching build progresses through `Soaking` to `Observing`. When ready, put the **exact live source name** in `writableTargets` in your Helm values and upgrade the chart. Choose the mode in the policy.

| Mode | What authorizes the controller to start a promotion |
| --- | --- |
| `Observe` | No live writes. Reports eligibility through policy status. |
| `Manual` | The policy's `approvedDigest` must match the full candidate digest after all checks pass. |
| `Automatic` | The candidate must pass every check and the soak. |

Use protected Git review or restricted Kubernetes RBAC for policy changes. Anyone who can edit the policy could choose Automatic. Manual mode checks a digest and does not enforce two-person approval. Restrict creation, status writes and deletion of Promotion records to trusted administrators and the controller.

## Recovery and limitations

- Flux status is sampled about every 15 seconds. When Flux briefly reports an already-applied Kustomization as progressing during a drift check, the controller reads it again after one second. The fresh read must pass all readiness checks. A failed check, changed artifact pair or gap over 45 seconds restarts the healthy period. Health reflects Flux conditions, with no independent pod probes or external metric checks.
- Before patching, the controller persists a `Promotion` with an immutable specification, rechecks eligibility and tests the target UID, resource version and prior pin. The live source remains active. The controller stops on an unexpected pin change.
- The target must converge and stay healthy for `healthyFor` within `timeout`. On timeout the controller restores the previous pin and verifies it with a fresh timeout. A rollback timeout requires operator attention. In-flight verification and rollback continue independently of later tag changes, backup availability and policy mode changes. Keep the target annotation and write access in place during recovery.
- A retained Promotion blocks another automatic attempt for that policy UID and digest. Inspect the record before deleting it. Prefer a corrected build with a new digest. Deleting a policy also garbage-collects its owned history and stops any in-flight verification. The live pin remains.
- This version does not discover applications, enforce shared freeze windows or manage Git pull requests. It relies on trustworthy manifest metadata and correctly configured consumer lists.

## Development

This is a [Kubebuilder](https://book.kubebuilder.io/) Go v4 project. The [PROJECT](PROJECT) file records the two namespaced APIs. The [manager](cmd/main.go) runs one [PromotionPolicy reconciler](internal/controller/promotionpolicy_controller.go). It owns the immutable Promotion specifications and advances their status. The records require no second reconciler.

Use Go 1.27, Make and Helm 3. The Makefile pins the generator, Kustomize and envtest tools under `bin/`. Kubebuilder 4.16.0 is needed only for scaffolding. Run `make help` for the target list.

```sh
make generate manifests    # DeepCopy methods, RBAC and CRDs
make build test lint
make verify-scaffold  # create and compile a throwaway API with the Kubebuilder CLI
go test -race ./...
make integration
make build-installer IMG=registry.example.com/platform/flux-promotion-controller:dev
```

The integration test starts a disposable API server and etcd, installs the generated and upstream Flux CRDs, and simulates Flux status updates. It fetches Kubernetes 1.37 test binaries unless you supply `KUBEBUILDER_ASSETS`. The canonical CRDs are under `config/crd/bases/`. Generation copies them to the chart and lint checks for drift. On upgrades apply any updated CRDs separately, as Helm installs the chart's CRDs only on first installation.

### Using Kustomize

`make install` installs only the CRDs. `make deploy IMG=...` installs the manager and CRDs into a cluster with an existing `flux-system` namespace. `make build-installer` produces `dist/install.yaml` without editing checked-in manifests. The default Role is namespace-scoped and grants no OCI patches. Select either this installation or Helm for a given namespace.

For a remote source, mount its read-only kubeconfig and supply `--source-kubeconfig`. Add named patch access only for the live targets and grant `get` on HelmReleases in each additional inventory namespace. The [lab overlay](config/overlays/kind/kustomization.yaml) and [installation script](test/e2e/kind.sh) demonstrate these changes. Review the [sample policy](config/samples/promotion_v1alpha1_promotionpolicy.yaml) and adapt it before use.

`make undeploy` removes the Kustomize manager and RBAC, retaining policies, CRDs and history. **Deleting the CRDs with `make uninstall` also deletes all promotion policies and history.** Neither command deletes the Flux namespace.

### Interactive lab and end-to-end test

Use Docker with an IPv4 kind network, kind, kubectl, Flux CLI, Helm 3, Bash and Python 3.11+. K9s is optional. The lab uses a local HTTP registry and synthetic Git revisions. Each real kind cluster runs the Flux source, Kustomize and Helm controllers. The controller runs only on dev2 and reads dev1 with a short-lived service account token.

- Run `make lab` for the [guided dev1/cluster-a → dev2/cluster-a demo](test/e2e/LAB.md) using Helm. Open Relay Coffee, run `manual`, wait for `AwaitingApproval`, then `approve`. Once verified, use `fail` to test rollback. Exiting removes the temporary resources.
- Run `make test-e2e` (also `make e2e`) for the automated Kustomize installation. The [scenario](test/e2e/scenario.py) checks mismatched revisions, manual approval, the destination pin, a deliberate Helm error, verified rollback and suppression of another attempt at the failed digest. It sends checkout requests and checks that the cluster-b control keeps its original pin and pods.

The two kind clusters form the A pair. Cluster-b is a separate namespace and policy in this lab. The test does not provision a second physical pair or exercise production registry retention.
