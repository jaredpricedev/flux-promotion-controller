# Flux promotion lab · dev2 → dev1

You operate the payments release. Each build produces two OCI artifacts from one synthetic Git revision. Dev2 follows its tag. Dev1 has a candidate that follows the dev1 tag and a live source pinned by digest. Each cluster has two local Helm releases, one in each of the east and west namespaces.

## Open the controls

- In the hosted playground, open the private Relay Coffee link and run `lab shell` in the terminal. For a second view, run `lab watch` in another terminal. A single command also works, for example `lab history` or `lab guide`.
- In a fresh checkout, run `make lab` with Docker, kind, kubectl, Flux CLI, Helm 3, Bash and Python 3.11 or newer. Open the loopback URL printed next to **Relay Coffee**. Exiting this local prompt stops the web server and removes the two temporary kind clusters and registry. The default kubeconfig is left alone.

Use the commands below at the **lab >** prompt. Use `watch` to follow a change, then Ctrl+C to return. Run `status` for one snapshot, `help` for commands and `exit` to leave. In the hosted playground, leaving the prompt keeps your lab running until the session expires.

## Try the running app

Relay Coffee shows the version served by each of the four Kubernetes Services. Pick **east** in dev1, select a drink and click **Test checkout**. The pod calculates the total and sends back a receipt with its version, environment, region and pod name. No payment details are needed and no money changes hands. Try the same request in dev2. Keep the page open to watch the live version and release activity update every few seconds. Each receipt records the version at order time.

In the terminal, try `order dev1 east` and `order dev2 west`. To find the receipt in the pod log, run `dev1 logs deployment/payments -n cluster-east --tail=5` before the pod is replaced.

### Watch with K9s

In separate hosted terminal tabs, run `k9s-dev2` and `k9s-dev1`. From the lab prompt, use `k9s dev2` or `k9s dev1` with K9s installed. Both open the pods view across all namespaces. Check the context in the header, filter with `/payments` and press Enter. Select a pod and press `l` to see orders. Press Esc to return.

Use `:deploy` for the running images, `:helmreleases` for regional upgrades and `:ocirepositories` for Flux sources. On dev1, try `:ppol` for the policy and `:promos` for individual attempts. Press Enter after each resource command. Use `:quit` to exit.

## First promotion

1. Run `status`. Note the live pin, the environment builds and the policy mode. If you already see **AwaitingApproval**, skip to step 3.
2. Run `manual`, then `watch`. The dev2 regions must both become healthy. After a 45-second soak the policy enters **AwaitingApproval**. Dev1 is still on the old pin.
3. Run `wrong`. Wait at least one 15-second poll. The dev2 digest cannot approve the dev1 build, even with the same revision. Check `status`.
4. Review the full candidate digest, run `approve`, then `watch`. Expect **Verifying**, then **Verified** or **Current**. The live pin should equal the dev1 candidate. Place a new order in dev1 east. Both dev1 regions should now serve the same version as dev2.
5. Run `history`. Compare `sourceDigest` (dev2), `digest` (dev1) and `previousDigest` (rollback). The history retains the result after the policy moves on.

## Test the gates

Start a new case when no promotion is active. New builds get unique IDs so cases can be repeated. Use `reset` between cases if desired. It resumes dev2 west, clears approval, and stages a fresh healthy pair in Observe mode. The live pin and history are preserved.

| Test | Run | Expected behavior |
| --- | --- | --- |
| Observe only | `observe` | After the soak, **Observing**. No pin change and no new promotion. |
| Change mode on the same builds | After Observing, `mode manual` | **AwaitingApproval**. The unchanged pair keeps its healthy time. |
| Automatic | `auto` | A fresh pair soaks, then dev1 deploys its own digest and verifies both regions. |
| Mismatched commits | `mismatch`, wait for **Waiting**, then `match` | Moving only the dev1 tag leaves the live source untouched. Publishing dev2 unblocks the same candidate. |
| Short revision | `invalid` | Both artifacts advertise the same short SHA. The policy requires a full Git revision and stays **Waiting**. |
| Missing consumer health | `gate`, then `resume` | Dev2 west is suspended. East alone cannot qualify. A fresh soak starts when west catches up. |
| Interrupt the soak | During **Soaking**, run `pause`, wait for **Waiting**, then `resume` | The previous healthy time is discarded. Watch for a new timer. |
| Stale approval | `manual`, then `wrong` when eligible | The wrong digest leaves dev1 pinned. Only an exact match permits the change. |
| Read-only boundary | `rbac` | Dev2 reads sources. Only the dev1 live source can be patched. The candidate and Secrets remain protected. |

## Break a release

Run `fail`, then `watch`. This publishes a healthy dev2 build and a dev1 build with a deliberate Helm template error only in west. Look for these results.

1. **Verifying**. Dev1 east advances. West reports **UpgradeFailed** and keeps serving the previous version. Place a test order in each dev1 region to see the split.
2. **Restart recovery**. During verification, run `restart`. Compare `history` and `dev1 get promotions -o yaml` before and after. The same attempt, start time and rollback target survive the leadership change.
3. **Timeout and rollback**. About two minutes after verification starts, the controller restores the previous digest. Watch dev1 east return to the old version. Both regions must be healthy there for 15 seconds before **RolledBack**. Try another checkout in east and compare its receipt with dev2, which keeps the new version.
4. **Retry suppression**. Leave the failed tag in place for another soak. Expect **Blocked** and a single record for the failed digest. Run `auto` to recover with a new digest.
5. **Moving tag during verification**. On a separate `fail` run, use `retag` during **Verifying**. The candidate changes while the in-flight attempt keeps its own rollback target. After rollback expect **Waiting** because dev2 and the new candidate differ.

Polling, leader election and image downloads can add time. **Prepared** and **RollingBack** may pass too quickly to see in a snapshot. Check `events`, `logs` and `history`.

## Inspect Kubernetes directly

The `dev1` and `dev2` commands pass arguments to kubectl with that cluster's lab kubeconfig. They default to the flux-system namespace and use lab administrator credentials. The promotion controller itself runs under a restricted service account.

```text
dev1 get ppol -o yaml
dev1 get promotions -o yaml
dev1 get ocirepositories
dev2 get kustomizations
dev2 get helmreleases -A
dev1 describe helmrelease payments -n cluster-west
dev1 get deployments,pods,services -n cluster-east -o wide
dev1 get leases
```

### Check enrollment protection

When no attempt is active, use `mode observe` and run the following commands one at a time. Wait for **Blocked** after the first command. Restore the annotation with the second command before running any other exercise.

```text
dev1 annotate ocirepository payments-2.0.0-dev1 promotion.jaredpricedev.io/managed-
dev1 annotate ocirepository payments-2.0.0-dev1 promotion.jaredpricedev.io/managed=true
```

### Check immutable history

After a promotion, take a record name from `history`. Replace NAME in the command below. The API should reject the dry run because the specification is immutable.

```text
dev1 patch promotion NAME --type=merge --dry-run=server -p '{"spec":{"timeout":"7m"}}'
```

## Test the remaining safeguards

From a checkout with Go 1.27, run `go test -v ./internal/controller -skip '^TestKubernetesAPI$'`. In the hosted playground use `lab-checks` from the regular terminal. These deterministic controller tests use simulated Kubernetes clients and leave the live clusters alone.

| Test | What it checks |
| --- | --- |
| TestDriftCheck | Brief Flux drift checks are reread. An unhealthy, changed or replaced resource cannot pass. |
| TestRequireHealthyConsumersAndRevision | Invalid revisions, failing Helm releases and monitoring gaps interrupt eligibility. |
| TestTagMovedAfterSoak | A changed candidate supersedes the prepared attempt before the write. |
| TestInterruptedPatchAndExternalChange | The controller resumes after a crash and stops if another writer changes the live pin. |
| TestRejectUnsafeTargets | An unpinned, unmanaged, stale or conflicting target cannot be patched. |
| TestStaleConsumerAndRollbackFailure | Stale health cannot pass verification. A rollback that cannot be verified ends in Failed. |

## What this demonstrates

The lab builds one checkout image per version and loads it into both kind clusters. Each image has its own version file. The controller pins the digest of the dev1 OCI configuration bundle. Flux applies the bundle and Helm deploys the selected image behind a Service with HTTP readiness checks. East and west are namespaces in each cluster.

The browser sends test orders through the lab server to fixed Kubernetes Service paths. Promotion and rollback decisions stay with the controller. The activity feed is temporary. Use `history` to see the controller's records. The registry uses plain HTTP on the isolated kind network. Keep the web server private and the kubeconfigs inside the lab.
