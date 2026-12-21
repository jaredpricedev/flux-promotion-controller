"""Exercise the live Flux controllers on the disposable pair created by kind.sh."""

import hashlib
import json
import os
import re
import shutil
import subprocess as sp
import time
from pathlib import Path

run = Path.cwd()
prefix = "e2e"
source = "flux-system"
sites = ["cluster-a", "cluster-b"]
primary, control = sites


def name(cluster, site=primary):
    return f"payments-dev{cluster}-{site}"


upstream = name(1)
target = name(2)
candidate = target + "-candidate"
read = os.environ["REGISTRY_READ"]
write = os.environ["REGISTRY_WRITE"]


def log(*args):
    print(time.strftime("%H:%M:%S", time.gmtime()), *args, flush=True)


def command(*args, data=None):
    p = sp.run(args, check=False, text=True, input=data, capture_output=True)
    if p.returncode:
        raise RuntimeError(str(args[:5]) + ": " + p.stderr[-1600:] + p.stdout[-200:])
    return p.stdout.strip()


def kubectl(cluster, *args, ns=source, data=None):
    return command(
        "kubectl",
        "--kubeconfig",
        str(run / ("dev" + str(cluster)) / "config"),
        "--request-timeout=75s",
        "-n",
        ns,
        *args,
        data=data,
    )


def get(cluster, kind, name, ns=source):
    return json.loads(kubectl(cluster, "get", kind, name, "-ojson", ns=ns))


def resource(kind, version, name, spec, ns=source, anno=None):
    return {
        "apiVersion": version,
        "kind": kind,
        "metadata": {"name": name, "namespace": ns, "annotations": anno or {}},
        "spec": spec,
    }


def create(cluster, objs):
    return kubectl(
        cluster,
        "create",
        "-f",
        "-",
        data=json.dumps({"apiVersion": "v1", "kind": "List", "items": objs}),
    )


def revision(build):
    return "main@sha1:" + hashlib.sha1(("git:payments/" + build).encode()).hexdigest()


APP_DIR = Path(__file__).with_name("app")
CHART_VERSION = "1.2.0"
IMAGE = f"payments-web-{write.split(':')[-1]}"


def load_app(build):
    # One image for both environments. Only the Flux bundles vary by environment.
    if not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}", build):
        raise ValueError("Invalid payments version")
    marker = run / "loaded" / IMAGE / build
    if marker.is_file():
        return
    image = f"{IMAGE}:{build}"
    log("Building", image)
    command(
        "docker", "build", "--build-arg", f"VERSION={build}", "-t", image, str(APP_DIR)
    )
    for cluster in (1, 2):
        context = kubectl(cluster, "config", "current-context")
        if not context.startswith("kind-"):
            raise RuntimeError(f"Expected a kind lab context, got {context}")
        command("kind", "load", "docker-image", image, "--name", context[5:])
    marker.parent.mkdir(parents=True, exist_ok=True)
    marker.touch()


def payments(cluster, region, order=None):
    # The fixed Service proxy path keeps the Kubernetes API off the browser.
    if cluster not in (1, 2) or region not in sites:
        raise ValueError("Unknown region")
    path = f"/api/v1/namespaces/{region}/services/payments:8080/proxy/"
    if order is not None:
        result = kubectl(
            cluster,
            "create",
            "--raw",
            path + "orders",
            "-f",
            "-",
            "--request-timeout=4s",
            data=json.dumps(order),
        )
    else:
        result = kubectl(
            cluster, "get", "--raw", path + "version", "--request-timeout=4s"
        )
    return json.loads(result)


def push(cluster, build, fail=False, *, annotation=None, site=primary):
    load_app(build)
    env = f"dev{cluster}"
    directory = run / "artifacts" / f"{env}-{site}-{build}-{'bad' if fail else 'good'}"
    directory.mkdir(parents=True, exist_ok=True)
    # The checkout can start serving while the independent release check fails.
    # Both HelmReleases are in this site's inventory, never the sibling's.
    for release in ("payments", "payments-check"):
        values = {
            "build": build,
            "environment": env,
            "region": site,
            "checkOnly": release == "payments-check",
            "broken": fail and release == "payments-check",
        }
        spec = {
            "chartRef": {
                "kind": "OCIRepository",
                "name": "payments-chart",
                "namespace": source,
            },
            "interval": "2m",
            "timeout": "2m",
            "values": values,
        }
        obj = resource("HelmRelease", "helm.toolkit.fluxcd.io/v2", release, spec, site)
        (directory / (release + ".yaml")).write_text(json.dumps(obj))
    git_revision = annotation or revision(build)
    result = command(
        "flux",
        "push",
        "artifact",
        f"oci://{write}/{prefix}/payments:{env}-{site}",
        "--insecure-registry",
        "--path",
        str(directory),
        "--source=https://example.org/payments",
        "--revision",
        git_revision,
        "-o",
        "json",
    )
    digest = json.loads(result)["digest"]
    log(
        "Pushed",
        env,
        site,
        build,
        "broken check" if fail else "good",
        digest,
        git_revision,
    )
    return digest


def repository(name, tag, digest=None, chart=False):
    ref = {"tag": tag}
    if digest:
        ref["digest"] = digest
    spec = {
        "url": "oci://"
        + read
        + "/"
        + prefix
        + "/payments"
        + ("-chart" if chart else ""),
        "ref": ref,
        "insecure": True,
        "interval": "2m" if (chart or digest) else "20s",
    }
    if chart:
        spec["layerSelector"] = {
            "mediaType": "application/vnd.cncf.helm.chart.content.v1.tar+gzip",
            "operation": "copy",
        }
    return resource(
        "OCIRepository",
        "source.toolkit.fluxcd.io/v1",
        name,
        spec,
        anno={"promotion.jaredpricedev.io/managed": "true"} if digest else None,
    )


def publish_chart():
    chart = run / f"chart-{CHART_VERSION}"
    (chart / "templates").mkdir(parents=True, exist_ok=True)
    (chart / "Chart.yaml").write_text(
        f"apiVersion: v2\nname: payments-chart\nversion: {CHART_VERSION}\n"
    )
    (chart / "values.yaml").write_text(f"imageRepository: {IMAGE}\n")
    shutil.copyfile(APP_DIR / "resources.yaml", chart / "templates" / "payments.yaml")
    command("helm", "package", str(chart))
    command(
        "helm",
        "push",
        f"payments-chart-{CHART_VERSION}.tgz",
        "oci://" + write + "/" + prefix,
        "--plain-http",
    )


def bootstrap(mode="Automatic"):
    publish_chart()
    pins = {}
    for cluster in (1, 2):
        resources = [repository("payments-chart", CHART_VERSION, chart=True)]
        for site in sites:
            digest = push(cluster, "initial", site=site)
            label = name(cluster, site)
            tag = f"dev{cluster}-{site}"
            resources.append(repository(label, tag, digest if cluster == 2 else None))
            if cluster == 2:
                pins[site] = digest
                resources.append(repository(label + "-candidate", tag))
            resources.append(
                resource(
                    "Kustomization",
                    "kustomize.toolkit.fluxcd.io/v1",
                    label,
                    {
                        "interval": "2m",
                        "prune": True,
                        "path": "./",
                        "sourceRef": {"kind": "OCIRepository", "name": label},
                    },
                )
            )
        log(create(cluster, resources))
    policies = []
    for site in sites:
        spec = {
            "mode": mode if site == primary else "Observe",
            "source": name(1, site),
            "candidate": name(2, site) + "-candidate",
            "sourceKustomizations": [name(1, site)],
            "targetKustomizations": [name(2, site)],
            "soak": "45s",
            "healthyFor": "15s",
            "timeout": "2m",
        }
        policies.append(
            resource(
                "PromotionPolicy",
                "promotion.jaredpricedev.io/v1alpha1",
                name(2, site),
                spec,
            )
        )
    log(create(2, policies))
    return pins


def wait_for(what, check, timeout=350):
    start = time.monotonic()
    last = ""
    while time.monotonic() - start < timeout:
        try:
            ok, state = check()
        except RuntimeError as e:
            ok, state = False, str(e)
        if state != last:
            log(what, state)
            last = state
        if ok:
            return
        time.sleep(3)
    raise TimeoutError(f"{what}: {last}")


def policy(phase, msg="", digest=None, site=primary):
    def check():
        state = get(2, "ppol", name(2, site)).get("status", {})
        cond = state.get("phase", "") + " " + state.get("message", "")
        return state.get("phase") == phase and msg in cond and (
            digest is None or state.get("candidateDigest") == digest
        ), cond

    wait_for("policy", check)


def assert_pin(expected, site=primary):
    obj = get(2, "ocirepository", name(2, site))
    spec = obj["spec"]
    assert spec["ref"]["digest"] == expected and not spec.get("suspend", False), spec
    log("dev2", site, "pin confirmed", expected)


def verify(cluster, build, locations=sites):
    def check(region):
        ns = region
        cm = get(cluster, "cm", "payments-runtime", ns)["data"]
        hr = get(cluster, "hr", "payments", ns)
        conditions = hr.get("status", {}).get("conditions", [])
        ready = next((c for c in conditions if c["type"] == "Ready"), {})
        expected = {"environment": f"dev{cluster}", "build": build, "region": region}
        current = ready.get("observedGeneration") == hr["metadata"]["generation"]
        healthy = current and ready.get("status") == "True"
        live = payments(cluster, region)
        ok = (
            cm == expected
            and healthy
            and live["version"] == build
            and live["region"] == region
            and live["environment"] == f"dev{cluster}"
        )
        return (
            ok,
            f"HTTP version={live['version']} pod={live['pod']} Ready={ready.get('status', '?')}",
        )

    for region in locations:
        wait_for(f"dev{cluster} {region}", lambda r=region: check(r))
        receipt = payments(cluster, region, {"item": "Flat white", "count": 2})
        assert receipt["version"] == build and receipt["cents"] == 900, receipt
        assert (
            receipt["region"] == region and receipt["environment"] == f"dev{cluster}"
        ), receipt
        log("Checkout", receipt["receipt"], receipt["pod"], receipt["version"])


def check_promotion(digest, phase, previous, backup):
    def check():
        runs = json.loads(kubectl(2, "get", "promotions", "-ojson"))["items"]
        active = [
            p
            for p in runs
            if p["spec"]["target"] == target and p["spec"]["digest"] == digest
        ]
        if not active:
            return False, "waiting for promotion"
        assert len(active) == 1
        p = active[0]
        assert p["spec"]["previousDigest"] == previous
        assert p["spec"]["sourceDigest"] == backup
        state = p.get("status", {})
        actual = state.get("phase")
        if (
            actual in ("Failed", "Superseded", "Verified", "RolledBack")
            and actual != phase
        ):
            raise AssertionError(f"Expected {phase}, got {state}")
        return actual == phase, str([actual, state.get("message")])

    wait_for("promotion", check, 480)


def run_tests():
    pins = bootstrap("Manual")
    for site in sites:
        policy("Current", site=site)
    for n in (1, 2):
        verify(n, "initial")
    siblings = {n: payments(n, control) for n in (1, 2)}

    def isolated():
        assert_pin(pins[control], control)
        for n in (1, 2):
            assert payments(n, control) == siblings[n], "sibling pod or version changed"
        assert not get(1, "ocirepository", upstream)["spec"]["ref"].get("digest")
        runs = json.loads(kubectl(2, "get", "promotions", "-ojson"))["items"]
        assert all(r["spec"]["target"] == target for r in runs)
        log("Control unchanged", siblings[2]["pod"])

    # A dev2-only change cannot qualify. Approve the dev2 manifest only after
    # the matching dev1 revision has completed its soak.
    good = push(2, "v1.0.1")
    policy("Waiting", "both builds", good)
    assert_pin(pins[primary])
    backup = push(1, "v1.0.1")
    assert backup != good
    verify(1, "v1.0.1", [primary])
    policy("Soaking", "", good)
    policy("AwaitingApproval", "", good)
    assert_pin(pins[primary])
    isolated()
    kubectl(
        2,
        "patch",
        "ppol",
        target,
        "--type=merge",
        "-p",
        json.dumps({"spec": {"approvedDigest": good}}),
    )
    check_promotion(good, "Verified", pins[primary], backup)
    verify(2, "v1.0.1", [primary])
    assert_pin(good)
    isolated()

    bad = push(2, "v1.0.2", True)
    second = push(1, "v1.0.2")
    kubectl(
        2,
        "patch",
        "ppol",
        target,
        "--type=merge",
        "-p",
        json.dumps({"spec": {"approvedDigest": None, "mode": "Automatic"}}),
    )
    verify(1, "v1.0.2", [primary])
    check_promotion(bad, "Verifying", good, second)
    assert_pin(bad)

    def broken():
        hr = get(2, "hr", "payments-check", primary)
        ready = next(
            (
                c
                for c in hr.get("status", {}).get("conditions", [])
                if c["type"] == "Ready"
            ),
            {},
        )
        return (
            hr["spec"]["values"]["broken"]
            and ready.get("status") == "False"
            and "deliberate verification failure" in ready.get("message", "")
        ), ready.get("reason", "Pending")

    wait_for("intentional Helm error", broken)
    verify(2, "v1.0.2", [primary])
    isolated()
    check_promotion(bad, "RolledBack", good, second)
    assert_pin(good)
    verify(2, "v1.0.1", [primary])
    verify(1, "v1.0.2", [primary])
    policy("Blocked", "already attempted", bad)
    assert_pin(good)
    isolated()
    log(
        "PASS: dev1/cluster-a -> dev2/cluster-a, mismatch, manual promotion, rollback, retry suppression, cluster-b isolation"
    )


if __name__ == "__main__":
    if not __debug__:
        raise RuntimeError("Run the test with Python assertions enabled")
    run_tests()
