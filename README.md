# flux-promotion-controller

A standalone Kubernetes controller for promoting **independently built OCI artifacts** between Flux environments. Run it on the primary management cluster. It watches the backup through a read-only kubeconfig and changes one field on an enrolled primary `OCIRepository` — `spec.ref.digest`.

**Alpha.** This first version covers one backup and one primary per installation. The default policy observes only. The Helm chart grants no OCI write access by default.

## How it works

Suppose CI builds payments twice from the same commit. It bakes different values into the two artifacts and reuses each environment's tag.

```text
                   Git commit 9a42…
                  /                \
         dev2 build A            dev1 build B
              |                       |
       backup source          candidate source     live source
       follows dev2 tag       follows dev1 tag     pinned to old digest
              |                       |                  |
       Flux consumers                 |                  |
       healthy for 30m   ──► match revision ──► pin B ──► verify
                                                         |
                                             timeout ──► restore old pin
```

The **candidate** is a second, unconsumed Flux source on the primary. Flux handles registry credentials, custom CAs and artifact metadata. This costs one additional artifact fetch and cache per application. Keep all Kustomizations and HelmReleases pointed at the **live** source. The promotion controller never suspends sources, retags images or pushes to Git.

Flux reports the upstream manifest digest in [`status.artifact.revision`](https://fluxcd.io/flux/components/source/ocirepositories/#artifact). The separate `status.artifact.digest` hashes Flux's local archive. The controller pins the primary manifest digest even if CI overwrites the tag again.

## Try it in a lab

Start with one application. See [the example policy and candidate](examples/payments.yaml) and [Helm values](examples/values.yaml). All names, registry URLs and credentials in these examples are placeholders.

### 1. Check the inputs

- Use Flux `OCIRepository/v1`, `Kustomization/v1` and `HelmRelease/v2`. Use the same source namespace on both clusters. The policy, candidate and live source share that namespace on the primary.
- Both builds must publish an identical `org.opencontainers.image.revision` manifest annotation containing a full Git SHA. A plain lowercase SHA, `sha1:<40 hex>`, `sha256:<64 hex>` or a ref-prefixed form like `main@sha1:<40 hex>` works. A short SHA, missing annotation or mismatch stops promotion. Use trusted builds and configure Flux signature verification as appropriate. A shared commit alone does not guarantee identical inputs.
- Keep the current and previous manifests available **by digest**, including after their tags move. Confirm the registry retention policy before enabling writes.
- List **every required consumer** in the policy. Both lists refer to Kustomizations in the source namespace. The controller checks each Kustomization's applied revision, current generation and Ready condition, then every HelmRelease in its local inventory. When there are no HelmReleases, the Kustomization must have `spec.wait: true` and a nonempty inventory. A HelmRelease may deploy remotely via `spec.kubeConfig`. The Kustomization itself must apply its inventory locally.

Inspect the backup and candidate sources with the appropriate context. Look for artifact revisions with different digests and matching Git annotations.

```sh
kubectl -n flux-system get ocirepository payments-2.0.0-dev2 --context dev2 \
  -o jsonpath='{.status.artifact.revision}{" "}{.status.artifact.metadata.org\.opencontainers\.image\.revision}{"\n"}'
```

### 2. Enroll a pinned live source

**Bootstrap with a known-good primary digest before the first reconciliation.** This controller cannot protect an initially unpinned source. For an existing app, confirm the deployed digest and set the pin before retiring a previous gate. Disable any other promotion writer for this source.

The live source must have the policy's name and the annotation below. For a new lab source, use `kubectl create` with the complete resource including the initial pin. This excerpt shows the relevant fields.

```yaml
metadata:
  name: payments-2.0.0-dev1
  namespace: flux-system
  annotations:
    promotion.jaredpricedev.io/managed: "true"
spec:
  url: oci://registry.example.com/payments
  ref:
    tag: 2.0.0-dev1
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
kubectl --context dev1 -n flux-system create secret generic dev2-reader \
  --from-file=kubeconfig=/path/to/dev2-readonly.kubeconfig
helm upgrade --install fpc ./charts/flux-promotion-controller \
  --kube-context dev1 -n flux-system -f examples/values.yaml
kubectl --context dev1 apply -f examples/payments.yaml
kubectl --context dev1 -n flux-system get promotionpolicies -w
```

Adapt the examples first. The release namespace determines which policies the controller watches. `helmReleaseNamespaces` grants read access to local HelmReleases in additional namespaces. No application Secret reads are required. Run one installation per namespace. Replicas use a Kubernetes Lease for leader election.

### 4. Review and enable one application

```sh
kubectl --context dev1 -n flux-system describe promotionpolicy payments-2.0.0-dev1
kubectl --context dev1 -n flux-system get promotions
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

Go 1.27, Helm 3 and Make are required for all checks.

```sh
make generate       # regenerate API deep copies and chart CRDs
make build
make test
make lint
go test -race ./...
KUBEBUILDER_ASSETS=/path/to/envtest/bin make integration
```

The integration test starts a disposable Kubernetes API server and etcd, loads the generated CRDs and upstream Flux CRDs, and simulates Flux status updates. It never contacts your clusters. Use [envtest binaries](https://book.kubebuilder.io/reference/envtest.html) for Kubernetes 1.36. On chart upgrades, apply updated CRDs separately because Helm installs resources in `crds/` only on first installation.

### Interactive two-cluster lab

Run `make lab` for a [guided dev2 → dev1 lab](test/e2e/LAB.md). Use the tools listed below with Python 3.11 or newer. Open the Relay Coffee URL printed by the script. Select east or west and try a test checkout. Each receipt shows the version baked into the running container and the pod that answered.

At the prompt, run `manual`, then `approve` once the candidate qualifies. Once both dev1 regions verify, run `fail` to watch a partial rollout and rollback. Use `order dev1 east` for a receipt in the terminal or `k9s dev1` to inspect pods if K9s is installed. Type `help` for all commands. Exiting stops the web server and removes both temporary clusters.

### Two-cluster test

Run `make e2e` with a local Docker daemon capable of running kind, an IPv4 kind network, Bash, kind, kubectl, the Flux CLI, Helm 3 and Python 3. The [test](test/e2e/kind.sh) builds this checkout and creates two temporary kind clusters with separate kubeconfigs. It installs the Flux source, Kustomize and Helm controllers on each. The promotion controller runs on dev1 with the chart's RBAC and a short-lived read-only dev2 credential. The test registry uses plain HTTP on the kind network and a random loopback port.

The [scenario](test/e2e/scenario.py) publishes separate OCI builds with synthetic Git revisions. East and west are namespaces on each management cluster. Each Helm release deploys a checkout service with an HTTP readiness probe. The test checks the Flux resources, the version returned by each service and sample order receipts in three cases.

1. Moving the dev1 tag alone leaves both dev1 releases on the initial digest.
2. A matching dev2 revision starts a 45-second soak. Dev1 then deploys its own digest and verifies both releases.
3. A deliberate Helm rendering error in dev1 west triggers a timeout. Both regions must return to the previous build, and the failed digest must be blocked from automatic retry.

The script removes its clusters, registry, temporary credentials and test images on exit. Remote workload clusters and production registry retention remain outside the scope of this test.
