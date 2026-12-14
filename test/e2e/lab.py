"""Interactive exercises on the disposable pair provisioned by kind.sh."""

import json
import shlex
import shutil
import subprocess
import sys
import time
from datetime import UTC, datetime
from pathlib import Path

import scenario as s

GUIDE = Path(__file__).with_name("LAB.md")
BACKUP = s.upstream
PENDING = Path("mismatch.json")
HELP = """Run lab <command> or use the command name at the lab prompt.

  status      Current policy, OCI digests and live HTTP versions
  order dev2 cluster-a   Send a sample checkout to dev1 or dev2, cluster-a or cluster-b
  k9s dev2          Open K9s for dev1 or dev2 if installed
  watch       Refresh every four seconds. Ctrl+C stops watching
  history     Promotion decisions, exact pins and rollback targets
  events      Kubernetes events for this policy
  logs        Recent controller logs
  rbac        Check both service accounts against the API servers
  guide       Full test plan, expected results and recovery steps

  observe     Stage two good builds and leave the live digest alone
  manual      Stage two good builds requiring approval
  wrong       Approve the dev1 digest. The gate should stay closed
  approve     Approve the exact eligible dev2 digest
  auto        Publish a fresh matching pair for automatic promotion
  mismatch    Publish only dev2 and wait for a matching dev1 revision
  match       Publish the missing dev1 build from mismatch
  invalid     Publish the same short Git SHA to both tags
  gate        Suspend dev1 cluster-a before publishing a matching pair
  pause       Suspend dev1 cluster-a during a soak
  resume      Resume dev1 cluster-a so a new soak can start
  fail        Publish a pair with a Helm error only in dev2 cluster-a
  restart     Restart the controller, including during verification
  retag       Move the candidate tag during verification
  reset       Return to Observe with a fresh good pair, retaining history

  mode observe|manual|auto   Change the gate on the current pair
  dev1 <args> / dev2 <args>  Run kubectl in that lab, default flux-system
  shell       Enter the interactive prompt. Use exit to leave"""

MODES = {"observe": "Observe", "manual": "Manual", "auto": "Automatic"}


def policy():
    return s.get(2, "promotionpolicy", s.target)


def artifact(obj):
    a = obj.get("status", {}).get("artifact", {})
    digest = a.get("revision", "").split("@")[-1]
    revision = a.get("metadata", {}).get("org.opencontainers.image.revision", "")
    return digest, revision


def short(value):
    return value.split(":")[-1][:12] if value else "—"


def board():
    p = policy()
    st, spec = p.get("status", {}), p["spec"]
    phase = st.get("phase", "Starting")
    now = datetime.now(UTC)
    print(f"PAYMENTS   dev1/cluster-a → dev2/cluster-a   {now:%H:%M:%S} UTC")
    message = (
        st.get("message", "")
        if phase != "AwaitingApproval"
        else "Review the dev2 candidate below"
    )
    print(f"{spec['mode']}  ·  {phase}  ·  {message}")
    print(
        f"Soak {spec['soak']}   Healthy {spec['healthyFor']}   Timeout {spec['timeout']}"
    )
    if st.get("healthySince"):
        since = datetime.fromisoformat(st["healthySince"])
        print(f"Backup healthy for {max(0, int((now - since).total_seconds()))}s")
    if st.get("activePromotion"):
        print("Active", st["activePromotion"])
    print("\nOCI source          Git SHA        Manifest       Live pin")
    for label, cluster, name in [
        ("dev1 source", 1, BACKUP),
        ("dev2 candidate", 2, s.candidate),
        ("dev2 live", 2, s.target),
    ]:
        obj = s.get(cluster, "ocirepository", name)
        digest, revision = artifact(obj)
        pin = obj["spec"]["ref"].get("digest")
        print(f"{label:19} {short(revision):14} {short(digest):14} {short(pin)}")
    upstream = s.get(1, "kustomization", BACKUP)
    if upstream["spec"].get("suspend"):
        print("Dev1 cluster-a is suspended. Use resume to restart the health check.")
    print("\nEnvironment         Serving version      Helm release           Check")
    for cluster in (1, 2):
        for region in s.sites:
            ns = region
            hr = s.get(cluster, "helmrelease", "payments", ns)
            conditions = hr.get("status", {}).get("conditions", [])
            ready = next((c for c in conditions if c["type"] == "Ready"), {})
            try:
                version = s.payments(cluster, region)["version"]
            except (RuntimeError, ValueError, KeyError):
                version = "Unavailable"
            check = s.get(cluster, "hr", "payments-check", ns)
            reason = next(
                (
                    c["reason"]
                    for c in check.get("status", {}).get("conditions", [])
                    if c["type"] == "Ready"
                ),
                "Pending",
            )
            label = f"dev{cluster} {region}"
            print(
                f"{label:19} {version:20} {ready.get('status', '?')}  {ready.get('reason', ''):19} {reason}"
            )
    if phase == "AwaitingApproval":
        print("\nReview dev2 candidate", st.get("candidateDigest"))
        approved = spec.get("approvedDigest")
        if not approved:
            print("Try wrong, then approve.")
        elif approved == st.get("candidateDigest"):
            print("Approval submitted. Waiting for reconciliation.")
        else:
            print("Approval does not match", approved)


def history():
    items = json.loads(s.kubectl(2, "get", "promotions", "-ojson"))["items"]
    if not items:
        print("No attempts yet.")
    for item in sorted(items, key=lambda x: x["metadata"]["creationTimestamp"]):
        meta, spec, status = item["metadata"], item["spec"], item.get("status", {})
        print(meta["creationTimestamp"], meta["name"], status.get("phase", "Prepared"))
        print(" ", status.get("message", ""))
        for key in ("revision", "sourceDigest", "digest", "previousDigest"):
            print(f"  {key:15} {spec[key]}")


def idle():
    p = policy()
    if p.get("status", {}).get("activePromotion"):
        raise RuntimeError(
            "An attempt is active. Wait for verification or rollback before changing the exercise."
        )
    return p


def patch_policy(mode, approved=None, p=None):
    if p is None:
        p = idle()
    # Avoid changing a policy that entered a promotion since the last read.
    patch = {
        "metadata": {"resourceVersion": p["metadata"]["resourceVersion"]},
        "spec": {"mode": MODES[mode], "approvedDigest": approved},
    }
    s.kubectl(2, "patch", "ppol", s.target, "--type=merge", "-p", json.dumps(patch))
    print(
        "Mode",
        MODES[mode],
        "·",
        "approval cleared" if not approved else "approved " + approved,
    )


def approve(wrong=False):
    p = idle()
    st = p.get("status", {})
    if p["spec"]["mode"] != "Manual" or st.get("phase") != "AwaitingApproval":
        raise RuntimeError(
            "Wait for Manual / AwaitingApproval. Use status to check the gate."
        )
    candidate = artifact(s.get(2, "ocirepository", s.candidate))[0]
    if not candidate or candidate != st.get("candidateDigest"):
        raise RuntimeError("Candidate changed. Wait for evaluation of the new build.")
    digest = st["sourceDigest"] if wrong else candidate
    if wrong and digest == candidate:
        raise RuntimeError("This pair has identical digests. Stage a new manual pair.")
    patch_policy("manual", digest, p)


def pause(suspend):
    idle()
    s.kubectl(
        1,
        "patch",
        "kustomization",
        BACKUP,
        "--type=merge",
        "-p",
        json.dumps({"spec": {"suspend": suspend}}),
    )
    print("dev1 cluster-a", "suspended" if suspend else "resumed")


def publish(cluster, build, broken=False, invalid=False):
    name = s.candidate if cluster == 2 else BACKUP
    digest = s.push(cluster, build, broken, annotation="deadbee" if invalid else None)
    s.kubectl(
        cluster,
        "annotate",
        "ocirepository",
        name,
        f"reconcile.fluxcd.io/requestedAt={time.time_ns()}",
        "--overwrite",
    )
    return digest


def next_version():
    # Reserve each label once, even when two terminals start a build.
    versions = Path("versions")
    versions.mkdir(exist_ok=True)
    serial = len(list(versions.iterdir())) + 1
    while True:
        label = f"v1.0.{serial}"
        try:
            (versions / label).mkdir()
            return label
        except FileExistsError:
            serial += 1


def stage(case):
    # Disable automatic writes before publishing. Do not enable the selected
    # mode until Flux has seen this candidate, even if the old pair qualified.
    patch_policy("observe")
    pause(case == "gate")
    build = next_version()
    PENDING.unlink(missing_ok=True)
    digest = publish(2, build, broken=case == "fail", invalid=case == "invalid")
    if case == "mismatch":
        PENDING.write_text(json.dumps({"build": build, "digest": digest}))
    else:
        publish(1, build, invalid=case == "invalid")

    def fetched():
        current = artifact(s.get(2, "ocirepository", s.candidate))[0]
        return current == digest, short(current)

    s.wait_for("dev2 candidate", fetched, 90)
    mode = "observe" if case == "reset" else case if case in MODES else "auto"
    if mode != "observe":
        patch_policy(mode)
    print("Use watch to follow the policy and the independent cluster-b control.")


def match():
    idle()
    if not PENDING.exists():
        raise RuntimeError("Start with mismatch.")
    pending = json.loads(PENDING.read_text())
    if artifact(s.get(2, "ocirepository", s.candidate))[0] != pending["digest"]:
        raise RuntimeError("Candidate changed. Start a new mismatch exercise.")
    publish(1, pending["build"])
    PENDING.unlink()


def permissions():
    oci = "ocirepositories.source.toolkit.fluxcd.io/"
    for n, verb, resource, allowed in [
        (1, "get", oci + BACKUP, True),
        (1, "patch", oci + BACKUP, False),
        (2, "patch", oci + s.target, True),
        (2, "patch", oci + s.candidate, False),
        (2, "patch", oci + s.name(2, s.control), False),
        (2, "get", "secrets", False),
    ]:
        result = subprocess.run(
            [
                "kubectl",
                "--kubeconfig",
                f"dev{n}/config",
                "-n",
                s.source,
                "auth",
                "can-i",
                verb,
                resource,
                "--as=system:serviceaccount:flux-system:fpc",
            ],
            text=True,
            capture_output=True,
            check=False,
        )
        answer = result.stdout.strip()
        if answer != ("yes" if allowed else "no") or result.returncode != int(
            not allowed
        ):
            raise RuntimeError(
                f"Unexpected permission for dev{n} {verb} {resource} {answer} {result.stderr}"
            )
        print(f"dev{n}   {answer:3}  {verb:5}  {resource}")


def dispatch(args):
    cmd, *rest = args or ["help"]
    if (
        cmd == "order"
        and len(rest) == 2
        and rest[0] in ("dev1", "dev2")
        and rest[1] in s.sites
    ):
        print(
            json.dumps(
                s.payments(
                    int(rest[0][-1]), rest[1], {"item": "Flat white", "count": 1}
                ),
                indent=2,
            )
        )
    elif cmd == "k9s" and rest in (["dev2"], ["dev1"]):
        if not shutil.which("k9s"):
            raise RuntimeError("Install K9s in the environment running the lab first.")
        config = str(s.run / rest[0] / "config")
        context = s.kubectl(int(rest[0][-1]), "config", "current-context")
        subprocess.run(
            ["k9s", "--kubeconfig", config, "--context", context, "-A", "-c", "pods"],
            check=False,
        )
    elif cmd in ("dev1", "dev2"):
        print(s.kubectl(int(cmd[-1]), *rest))
    elif cmd == "mode" and len(rest) == 1 and rest[0] in MODES:
        patch_policy(rest[0])
    elif rest:
        raise RuntimeError("Use help for command syntax.")
    elif cmd == "status":
        board()
    elif cmd == "watch":
        try:
            while True:
                if sys.stdout.isatty():
                    print("\033[2J\033[H", end="")
                board()
                print("\nCtrl+C to stop watching", flush=True)
                time.sleep(4)
        except KeyboardInterrupt:
            print()
    elif cmd == "history":
        history()
    elif cmd == "rbac":
        permissions()
    elif cmd == "events":
        print(
            s.kubectl(
                2,
                "get",
                "events",
                "--field-selector",
                f"involvedObject.name={s.target}",
                "--sort-by=.metadata.creationTimestamp",
            )
        )
    elif cmd == "logs":
        print(s.kubectl(2, "logs", "deployment/fpc", "--tail=20"))
    elif cmd in (*MODES, "fail", "gate", "invalid", "mismatch", "reset"):
        stage(cmd)
    elif cmd == "match":
        match()
    elif cmd in ("wrong", "approve"):
        approve(cmd == "wrong")
    elif cmd in ("pause", "resume"):
        pause(cmd == "pause")
    elif cmd == "restart":
        print(s.kubectl(2, "rollout", "restart", "deployment/fpc"))
        print(s.kubectl(2, "rollout", "status", "deployment/fpc", "--timeout=90s"))
    elif cmd == "retag":
        if policy().get("status", {}).get("phase") != "Verifying":
            raise RuntimeError("Use retag during Verifying, for example during fail.")
        publish(2, next_version())
    elif cmd == "guide":
        print(GUIDE.read_text())
    elif cmd in ("help", "-h", "--help"):
        print(HELP)
    else:
        raise RuntimeError("Unknown command. Use help.")


def main():
    if not all(Path(f"dev{n}/config").is_file() for n in (1, 2)):
        raise RuntimeError("Missing lab kubeconfigs. Start with make lab.")
    if sys.argv[1:] != ["shell"]:
        if len(sys.argv) == 1:
            board()
            print()
        dispatch(sys.argv[1:])
        return
    board()
    print("\nType help for commands or guide for all exercises.")
    while True:
        try:
            args = shlex.split(input("lab > "))
            if args in (["exit"], ["quit"]):
                return
            if args:
                dispatch(args)
        except (EOFError, KeyboardInterrupt):
            print()
            return
        except (RuntimeError, ValueError, TimeoutError) as e:
            print(e)


if __name__ == "__main__":
    try:
        main()
    except (RuntimeError, TimeoutError) as e:
        sys.exit(str(e))
