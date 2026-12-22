# flux-promotion-controller

A Kubernetes controller that promotes an OCI artifact from one Flux cluster to another **when each cluster has its own build**. It runs on the target cluster, reads the source cluster through a read-only kubeconfig, and changes exactly one field: `spec.ref.digest` on an enrolled `OCIRepository`.

It never suspends sources, retags images, pushes to a registry or writes to Git.

> **Alpha.** One source cluster and one target cluster per installation. The default mode only observes, and the Helm chart grants no write access until you name a target.

## Contents

- [How it works](#how-it-works)
- [Try it](#try-it)
- [Set up your own pair](#set-up-your-own-pair)
- [API reference](#api-reference)
- [Phases](#phases)
- [Recovery](#recovery)
- [Limitations](#limitations)
- [Development](#development)

## How it works

CI builds the same Git commit once per environment. The two bundles have different digests because each can carry its own configuration. The controller treats them as the same release when both carry the same `org.opencontainers.image.revision` annotation.

| Term | Cluster | What it is |
| --- | --- | --- |
| **Source** | source (e.g. dev1) | An `OCIRepository` that follows the source tag. Its consumers prove the release is healthy. |
| **Candidate** | target (e.g. dev2) | A second `OCIRepository` that follows the target tag. Nothing consumes it. The controller reads the new digest from its status. |
| **Live source** | target | The `OCIRepository` your Kustomizations and HelmReleases consume. It is pinned by digest, and the controller moves that pin. |

```text
 source cluster (read-only)            target cluster (controller runs here)

 OCIRepository  payments-dev1          OCIRepository  payments-dev2-candidate
 follows tag dev1                      follows tag dev2          (unconsumed)
        │                                       │
        ▼                                       │  same Git revision?
 Kustomizations + HelmReleases                  │  source healthy for `soak`?
 healthy for `soak`  ──────────────────────────►│  mode allows it?
                                                ▼
                                       OCIRepository  payments-dev2   (live)
                                       spec.ref.digest: old ──► new
                                                │
                                                ▼
                                       healthy for `healthyFor` within `timeout`
                                         yes ─► Verified
                                         no  ─► restore the old digest ─► RolledBack
```

A promotion goes through these gates in order:

1. **Match.** The candidate and the source report the same full Git revision.
2. **Soak.** Every listed source Kustomization, and every HelmRelease in its inventory, stays Ready on that exact artifact for `soak`.
3. **Authorize.** `Observe` stops here and reports. `Manual` waits for `approvedDigest`. `Automatic` continues.
4. **Record.** The controller creates an immutable `Promotion` holding the new digest and the digest to roll back to.
5. **Pin.** It patches the live source, guarded by the object's UID, resource version and previous digest.
6. **Verify.** The target consumers must stay healthy for `healthyFor` within `timeout`. Otherwise the controller restores the previous digest and verifies that instead. A target that is healthy when the deadline passes, such as after a controller outage, is allowed to finish its `healthyFor` period; the first unhealthy sample after the deadline starts the rollback. A target the controller cannot read is treated as unhealthy once the deadline has passed and its last good sample is more than 45 seconds old.

Flux reports the upstream manifest digest in [`status.artifact.revision`](https://fluxcd.io/flux/components/source/ocirepositories/#artifact). The controller pins that digest, so the pin stays correct if CI moves the tag again. (`status.artifact.digest` is a hash of Flux's local archive and is not used.)

Using a candidate source means Flux handles registry credentials, custom CAs and artifact metadata. The cost is one extra artifact fetch and cache per application.

## Try it

The lab creates two kind clusters with real Flux controllers, a local registry and a small demo app.

```sh
make lab        # interactive: guided demo with a web page and a prompt
make test-e2e   # automated: promotion, failed release, rollback, retry suppression
```

You need Docker, kind, kubectl, the Flux CLI, Helm 3, Bash and Python 3.11+. See the [lab guide](test/e2e/LAB.md) for the exercises.

## Set up your own pair

Start with one application. The files in [`examples/`](examples) contain a candidate source, a policy and Helm values. Every name, URL and credential in them is a placeholder.

### 1. Check the prerequisites

- Flux `OCIRepository/v1`, `Kustomization/v1` and `HelmRelease/v2`.
- The source, candidate, live source, policy and the listed Kustomizations all live in **one namespace**, and it has the same name on both clusters.
- Both builds publish the same `org.opencontainers.image.revision` manifest annotation with a **full** Git SHA. Accepted forms: 40 or 64 lowercase hex characters, `sha1:<40 hex>`, `sha256:<64 hex>`, or any of these after a ref prefix such as `main@sha1:<40 hex>`. A short SHA, a missing annotation or a mismatch stops promotion.
- The registry keeps the current and previous manifests reachable **by digest** after their tags move. Rollback depends on this, so check your retention policy.
- Each listed Kustomization applies locally (no `spec.kubeConfig`) and either has HelmReleases in its inventory or sets `spec.wait: true`. HelmReleases may deploy remotely.

A matching Git revision does not prove the two builds had identical inputs. Use trusted builds and Flux signature verification where that matters.

To see what the controller will compare, print the digest and Git revision of a source:

```sh
kubectl --context dev1 -n flux-system get ocirepository payments-dev1-cluster-a \
  -o jsonpath='{.status.artifact.revision}{"  "}{.status.artifact.metadata.org\.opencontainers\.image\.revision}{"\n"}'
```

### 2. Pin and enroll the live source

The live source must:

- have the **same name as the policy**,
- carry the annotation `fluxpromotion.io/managed: "true"`,
- already be pinned to a known-good digest.

```yaml
apiVersion: source.toolkit.fluxcd.io/v1
kind: OCIRepository
metadata:
  name: payments-dev2-cluster-a
  namespace: flux-system
  annotations:
    fluxpromotion.io/managed: "true"
spec:
  interval: 5m
  url: oci://registry.example.com/payments
  ref:
    tag: dev2-cluster-a
    digest: sha256:<known-good-target-manifest-digest>
```

The controller refuses a target that is suspended, unpinned or not annotated. It also refuses one whose digest field is owned by another server-side apply manager, because that manager would revert the next promotion. Keep `spec.ref.digest` out of whatever applies the rest of this object from Git, and turn off any other tool that writes it.

The candidate uses the same `url` and `tag` with no `digest` and no `semver`. See [`examples/payments.yaml`](examples/payments.yaml).

### 3. Install in Observe mode

This repository does not publish images. Build one and push it to a registry your cluster can pull from:

```sh
make docker-build docker-push IMG=registry.example.com/platform/flux-promotion-controller:dev
```

On the **source** cluster, create a ServiceAccount that can only `get` the `OCIRepository` and `Kustomization` objects in the source namespace, plus `HelmRelease` objects in each namespace your inventories deploy to. Put its credentials in a self-contained kubeconfig (embedded CA and token).

On the **target** cluster:

```sh
kubectl --context dev2 -n flux-system create secret generic dev1-reader \
  --from-file=kubeconfig=/path/to/dev1-readonly.kubeconfig

helm upgrade --install fpc ./charts/flux-promotion-controller \
  --kube-context dev2 -n flux-system -f examples/values.yaml

kubectl --context dev2 apply -f examples/payments.yaml
kubectl --context dev2 -n flux-system get promotionpolicies -w
```

| Helm value | Default | Purpose |
| --- | --- | --- |
| `image.repository`, `image.tag` | `flux-promotion-controller`, `dev` | Your controller image. |
| `sourceKubeconfigSecret` | `""` | Secret with key `kubeconfig` for the source cluster. Leave empty to read sources from the local cluster. |
| `writableTargets` | `[]` | Live sources the controller may patch, by exact name. Empty means no writes are possible. |
| `helmReleaseNamespaces` | `[]` | Extra target-cluster namespaces whose HelmReleases appear in your inventories. |

The controller watches policies only in its release namespace. Run one installation per namespace. It needs no access to application Secrets. Restart it after rotating the kubeconfig Secret.

### 4. Review, then enable writes

```sh
kubectl --context dev2 -n flux-system describe promotionpolicy payments-dev2-cluster-a
kubectl --context dev2 -n flux-system get promotions
```

A policy that reaches `Observing` has passed every gate. To let the controller act on it:

1. Add the live source name to `writableTargets` and upgrade the chart.
2. Set `spec.mode` on the policy.

| Mode | What allows a promotion to start |
| --- | --- |
| `Observe` | Nothing. The policy reports that the candidate qualifies. |
| `Manual` | `spec.approvedDigest` equals the candidate digest, after all gates pass. |
| `Automatic` | Passing all gates. |

Anyone who can edit a policy can set `Automatic`, and `Manual` checks a digest rather than who set it. Protect policy changes with Git review or RBAC. Limit create, delete and status writes on `Promotion` objects to administrators and the controller.

## API reference

Group `fluxpromotion.io`, version `v1alpha1`. Both kinds are namespaced.

### PromotionPolicy (`ppol`)

| Field | Default | Description |
| --- | --- | --- |
| `metadata.name` | | Must equal the name of the live `OCIRepository`. |
| `spec.source` | | `OCIRepository` on the source cluster. |
| `spec.candidate` | | Unconsumed `OCIRepository` on the target cluster that follows the target tag. |
| `spec.sourceKustomizations` | | Kustomizations on the source cluster that consume `source`. All must be healthy. |
| `spec.targetKustomizations` | | Kustomizations on the target cluster that consume the live source. All must be healthy. |
| `spec.mode` | `Observe` | `Observe`, `Manual` or `Automatic`. |
| `spec.approvedDigest` | | Manual mode only. The exact candidate digest, `sha256:<64 hex>`. |
| `spec.soak` | `30m` | How long the source must stay healthy before promotion. |
| `spec.healthyFor` | `5m` | How long the target must stay healthy after the pin changes. |
| `spec.timeout` | `15m` | Limit for verification, and separately for rollback verification. Must exceed `healthyFor`. |

List **every** Kustomization that consumes each source. All consumers of the live source move when its pin changes, whether or not you listed them.

Status reports `phase`, `message`, the Git `revision`, `sourceDigest`, `candidateDigest`, `currentDigest`, `activePromotion`, `healthySince` and a `Ready` condition.

### Promotion (`promos`)

Created by the controller, one per policy and target digest. The spec is immutable.

| Field | Description |
| --- | --- |
| `spec.target`, `spec.targetUID` | The live source that was patched. |
| `spec.revision` | Git revision shared by both builds. |
| `spec.sourceDigest` | Digest that soaked on the source cluster. |
| `spec.digest` | Digest promoted on the target cluster. |
| `spec.previousDigest` | Digest restored on rollback. |
| `spec.healthyFor`, `spec.timeout`, `spec.targetKustomizations` | Copied from the policy when the promotion was recorded. |
| `status.phase`, `status.message` | Progress; see below. |

### Annotation

`fluxpromotion.io/managed: "true"` on the live `OCIRepository` enrolls it. Removing the annotation stops the controller from patching that object.

## Phases

While a promotion is active, the policy shows the promotion's phase.

| Policy phase | Meaning |
| --- | --- |
| `Current` | The live source already runs the candidate digest. |
| `Waiting` | A gate has not passed yet: revisions differ, a source is not ready, or a consumer is unhealthy. The message says which. |
| `Soaking` | The pair matches; counting continuous source health. |
| `Observing` | Qualified, mode is `Observe`. |
| `AwaitingApproval` | Qualified, mode is `Manual`, and `approvedDigest` does not match. |
| `Blocked` | Needs an operator: the target is not enrolled or pinned, the configuration is invalid, or this digest was already attempted. |
| `Failed` | The record of an in-flight promotion was deleted. Shown once; inspect the live pin. |
| `Error` | A write or an unexpected API call failed. The controller retries. |

| Promotion phase | Meaning |
| --- | --- |
| *(empty)* / `Prepared` | Recorded, not yet pinned. |
| `Verifying` | Pinned to the new digest; waiting for `healthyFor`. |
| `Verified` | Final. The new digest is healthy. |
| `RollingBack`, `Restoring` | Verification timed out; the previous digest is being restored and verified. |
| `RolledBack` | Final. The previous digest is back and healthy. |
| `Superseded` | Final. The candidate, source or policy changed before the pin was written. Nothing was changed. |
| `Failed` | Final. The pin was changed by someone else, or rollback could not be verified. Needs an operator. |

## Recovery

- **A promotion rolled back.** The policy goes to `Blocked` for that digest. Publish a corrected build; a new digest starts a new attempt. To retry the same digest, inspect and then delete its `Promotion`.
- **A promotion is `Failed`.** The controller has stopped and will not overwrite the pin. Check `spec.ref.digest` on the live source against `digest` and `previousDigest` in the record, set the pin you want, then delete the record if you need that digest again.
- **The controller restarts.** All progress is stored in the `Promotion` and policy status, so a new leader resumes verification or rollback where it stopped.
- **The tag moves, the source cluster is unreachable, or the mode changes during verification.** The in-flight promotion continues against its recorded digests. Keep the annotation and write access in place until it finishes.
- **An in-flight `Promotion` is deleted.** The controller cannot roll back without the record. The policy reports `Failed` once with a warning event, leaves the pin alone, and then evaluates the live source as it finds it. Check the pin yourself.
- **A policy is deleted.** Its `Promotion` history is garbage-collected and any in-flight verification stops. The live pin stays where it is.

## Limitations

- Health means Flux conditions, sampled every 15 seconds. There are no pod probes or metric checks. An unhealthy sample or a changed artifact pair restarts the soak. A read that fails (for example, the source cluster is briefly unreachable) is retried after 5 seconds and keeps the soak, as long as the next good sample arrives within 45 seconds of the last one.
- A digest is attempted once per policy. This also applies to a digest that was promoted successfully earlier, so moving the tags back to an older pair does not promote it; delete the old `Promotion` or pin it by hand.
- One source cluster and one target cluster per installation, and one namespace per installation.
- The controller does not discover applications, follow nested Kustomizations, enforce freeze windows or open pull requests.
- The source kubeconfig is read once at start-up.
- CRDs ship in the chart's `crds/` directory, which Helm installs only on first install. Apply updated CRDs yourself when upgrading.

## Development

This is a [Kubebuilder](https://book.kubebuilder.io/) go/v4 project with two namespaced APIs and one reconciler.

| Path | Contents |
| --- | --- |
| [`api/v1alpha1`](api/v1alpha1) | `PromotionPolicy` and `Promotion` types. |
| [`cmd/main.go`](cmd/main.go) | Manager, flags and clients. |
| [`internal/controller`](internal/controller) | The reconciler: gates (`promotionpolicy_controller.go`), Flux health checks and the guarded patch (`flux.go`), verification and rollback (`rollout.go`). |
| [`config`](config) | Kustomize install. `config/crd/bases` holds the canonical CRDs. |
| [`charts/flux-promotion-controller`](charts/flux-promotion-controller) | Helm install. Its CRDs are copied from `config/crd/bases` by `make manifests`. |
| [`test/e2e`](test/e2e) | The kind lab and end-to-end scenario. |

You need Go 1.27, Make and Helm 3. The Makefile downloads pinned versions of controller-gen, Kustomize and envtest into `bin/`.

```sh
make help                  # list targets
make generate manifests    # DeepCopy methods, RBAC and CRDs
make build test lint       # compile, unit tests, chart lint and CRD drift check
make integration           # API tests against a real kube-apiserver (envtest)
make test-e2e              # two kind clusters with real Flux controllers
make verify-scaffold       # needs the Kubebuilder 4.16.0 CLI
```

`make integration` downloads Kubernetes 1.37 test binaries unless `KUBEBUILDER_ASSETS` is set. Flux status is simulated in unit and integration tests; only the e2e test runs real Flux controllers.

### Installing with Kustomize instead of Helm

```sh
make install                      # CRDs only
make deploy IMG=<image>           # CRDs and manager into an existing flux-system namespace
make build-installer IMG=<image>  # render dist/install.yaml
make undeploy                     # remove the manager and RBAC; keeps CRDs, policies and history
make uninstall                    # remove the CRDs, which deletes every policy and Promotion
```

The default Role is namespace-scoped and cannot patch any `OCIRepository`. For a real pair, add an overlay that mounts the source kubeconfig, passes `--source-kubeconfig`, grants `patch` on each live source by name, and grants `get` on HelmReleases in other inventory namespaces. The [kind overlay](config/overlays/kind/kustomization.yaml) and [`test/e2e/kind.sh`](test/e2e/kind.sh) show each of these. Use either Kustomize or Helm in a namespace, not both.
