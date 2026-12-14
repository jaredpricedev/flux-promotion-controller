# Flux promotion lab · dev1/cluster-a → dev2/cluster-a

The two kind clusters represent matching sites in one development environment. Flux on **dev1** follows a tag. On **dev2** the candidate follows its own tag, and the live OCIRepository is pinned by digest. The controller on dev2 checks both bundles for the same Git revision before promoting the dev2 digest.

| Workload | Source | Target | Who can change the live pin |
| --- | --- | --- | --- |
| Payments | dev1/cluster-a | dev2/cluster-a | The controller on dev2 after all gates pass |
| Control | dev1/cluster-b | dev2/cluster-b | The controller has no patch access |

Cluster-b uses a separate namespace, source, candidate, policy and live pin on the **same two kind clusters**. It stays in Observe mode so you can check isolation. Every namespace has two HelmReleases. `payments` serves orders and `payments-check` is a small release used to demonstrate a failed verification while the app still serves traffic.

## Start here

- In the hosted playground, open the private Relay Coffee link and run `lab shell`. You can also issue a single command from the regular terminal with a `lab` prefix, such as `lab status`, `lab guide` or `lab approve`.
- In a checkout, run `make lab` with Docker, kind, kubectl, Flux CLI, Helm 3, Bash and Python 3.11+. Open the loopback URL printed next to **Relay Coffee**. The script prints a temporary command path for use from another terminal. Keep the original prompt open. Exiting it removes the clusters, registry and web server. The default kubeconfig is untouched.

Use the commands below at the **lab >** prompt. Run `watch` to refresh the console and Ctrl+C to return. In the hosted playground, leaving your prompt keeps the lab running until the session expires.

## Follow a successful release

1. Run `status`. Note the live pin and versions. If you see **AwaitingApproval**, go to step 3.
2. Run `manual`, then `watch`. Both HelmReleases on dev1/cluster-a must be healthy for 45 seconds. Dev2 keeps its old pin during this time.
3. Pick cluster-a on both cards in Relay Coffee. Click **Test checkout** and compare the receipts. Each order returns the pod name, its baked-in version and a test total. Try `order dev1 cluster-a` and `order dev2 cluster-a` in the console. No money changes hands.
4. Optionally run `wrong` and wait for a 15-second poll. The source digest cannot approve the dev2 bundle, even though the two bundles have the same Git revision.
5. Review the full dev2 candidate digest in `status`. Run `approve`, then `watch`. Expect **Verifying**, then **Verified** or **Current**. Both sides of cluster-a now serve the new version. Check that cluster-b still serves its original version.
6. Run `history`. Compare `sourceDigest` (dev1), `digest` (dev2) and `previousDigest` (the rollback point). Compare a new receipt with `dev2 logs deployment/payments -n cluster-a --tail=5`.

## Break a release

Run `fail`, then `watch`. This publishes a healthy dev1 build and a matching dev2 build with a deliberate rendering error in **payments-check**. The controller switches to Automatic for this exercise.

1. During **Verifying**, place an order on dev2/cluster-a. The app serves the new version while the check reports **UpgradeFailed**. Run `dev2 describe helmrelease payments-check -n cluster-a` and look for `deliberate verification failure`.
2. Optional restart test. During verification run `restart`. Use `history` and `dev2 get promos -o yaml` to confirm the attempt and rollback target survive.
3. After the two-minute verification timeout, the controller restores the previous dev2 pin. Watch for **Restoring**, then **RolledBack** after a fresh 15-second health check. Order again on dev2. Dev1 keeps the new version. The original cluster-b pod and digest should be unchanged.
4. Leave the failed candidate in place. After another soak, expect **Blocked** and just one attempt for the failed digest. Run `auto` to recover with a fresh build.
5. On a separate failure run, use `retag` during **Verifying**. The in-flight attempt keeps its original rollback target. After rollback expect **Waiting** because the new dev2 candidate differs from dev1.

Polling and reconciliation add time. **Prepared** and **RollingBack** may pass too quickly to see in a snapshot. Check `events`, `logs` and `history`.

## Watch with K9s

In separate hosted terminal tabs run `k9s-dev1` and `k9s-dev2`. At the lab prompt use `k9s dev1` or `k9s dev2` with K9s installed. Check the context in the header. Use `:pods` and filter with `/payments`. Select a pod and press `l` for its logs, then Esc to return.

Use `:deploy` for images, `:helmreleases` for upgrades and `:ocirepositories` for sources. On dev2, use `:ppol` for policies and `:promos` for attempts. Press Enter after each resource command. Use `:quit` to exit.

## Test the gates

Start a new case when no attempt is active. `reset` resumes the dev1 Kustomization, clears approval and publishes a fresh matching pair in Observe mode. It preserves the live pin and history.

| Test | Run | Expected behavior |
| --- | --- | --- |
| Observe | `observe` | **Observing** after the soak. No pin change. |
| Change mode | After Observing, `mode manual` | **AwaitingApproval** for the unchanged pair, retaining its healthy time. |
| Automatic | `auto` | A fresh pair soaks, then dev2 promotes and verifies its digest. |
| Mismatched commits | `mismatch`, wait for **Waiting**, then `match` | Moving only the dev2 tag leaves the live pin untouched. Publishing dev1 unblocks the candidate. |
| Short revision | `invalid` | Both bundles advertise a short SHA. The policy stays **Waiting**. |
| Missing consumer | `gate`, then `resume` | Dev1's Kustomization is suspended. The soak starts after it catches up. |
| Interrupted soak | During **Soaking**, `pause`, wait for **Waiting**, then `resume` | The old healthy time is discarded. |
| Stale approval | `manual`, then `wrong` when eligible | Only the exact candidate digest permits the change. |
| Permissions | `rbac` | Read-only source, patch only the dev2/cluster-a live pin. Candidate, Secrets and cluster-b remain protected. |

## Inspect Kubernetes directly

The `dev1` and `dev2` commands pass arguments to kubectl with lab administrator credentials and default to the flux-system namespace. The controller runs under a restricted ServiceAccount.

```text
dev2 get ppol -o yaml
dev2 get promotions -o yaml
dev2 get ocirepositories
dev1 get kustomizations
dev2 get helmreleases -A
dev2 get deployments,pods,services -n cluster-a -o wide
dev2 get pods -n cluster-b
dev2 get leases
```

### Check enrollment protection

When idle, use `mode observe` and run these commands one at a time. Wait for **Blocked** after the first. Restore the annotation with the second before continuing.

```text
dev2 annotate ocirepository payments-dev2-cluster-a promotion.jaredpricedev.io/managed-
dev2 annotate ocirepository payments-dev2-cluster-a promotion.jaredpricedev.io/managed=true
```

### Check immutable history

Replace NAME with a record from `history`. The API should reject the server-side dry run.

```text
dev2 patch promotion NAME --type=merge --dry-run=server -p '{"spec":{"timeout":"7m"}}'
```

## Test the remaining safeguards

From a checkout with Go 1.27, run `go test -v ./internal/controller -skip '^TestKubernetesAPI$'`. These deterministic controller tests use simulated Kubernetes clients and leave the live clusters alone.

| Test | What it checks |
| --- | --- |
| TestDriftCheck | Brief Flux drift checks are reread. An unhealthy, changed or replaced resource cannot pass. |
| TestRequireHealthyConsumersAndRevision | Invalid revisions, failing Helm releases and monitoring gaps interrupt eligibility. |
| TestTagMovedAfterSoak | A changed candidate supersedes the prepared attempt before the write. |
| TestInterruptedPatchAndExternalChange | The controller resumes after a crash and stops if another writer changes the live pin. |
| TestRejectUnsafeTargets | An unpinned, unmanaged, stale or conflicting target cannot be patched. |
| TestStaleConsumerAndRollbackFailure | Stale health cannot pass verification. A rollback that cannot be verified ends in Failed. |

## Lab boundaries

The lab builds one image per version, loads it into both nodes and pushes separate OCI bundles with synthetic revision annotations. Flux applies the selected bundle. Each app has HTTP readiness probes. Browser orders go through fixed Kubernetes Service paths. Controller decisions use Flux status. The activity feed is temporary and `history` reads the stored records.

The registry uses plain HTTP on the kind network. Keep the kubeconfigs private. The web server has no login of its own. Leave the default loopback binding on a workstation. Only set `LAB_HOST` and `LAB_PORT` behind a private authenticated playground endpoint.
