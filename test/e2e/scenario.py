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
app = "payments-2.0.0-"
target = app + "dev1"
candidate = target + "-candidate"
regions = ["east", "west"]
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
CHART_VERSION = "1.1.1"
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
    command("docker", "build", "--build-arg", f"VERSION={build}", "-t", image, str(APP_DIR))
    for cluster in (1, 2):
        context = kubectl(cluster, "config", "current-context")
        if not context.startswith("kind-"):
            raise RuntimeError(f"Expected a kind lab context, got {context}")
        command("kind", "load", "docker-image", image, "--name", context[5:])
    marker.parent.mkdir(parents=True, exist_ok=True)
    marker.touch()


def payments(cluster, region, order=None):
    # The fixed Service proxy path keeps the Kubernetes API off the browser.
    if cluster not in (1, 2) or region not in regions:
        raise ValueError("Unknown region")
    path = f"/api/v1/namespaces/cluster-{region}/services/payments:8080/proxy/"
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
        result = kubectl(cluster, "get", "--raw", path + "version", "--request-timeout=4s")
    return json.loads(result)


def push(cluster, build, fail=False, *, annotation=None):
    load_app(build)
    name = "dev" + str(cluster)
    directory = run / "artifacts" / (name + "-" + build + ("-broken" if fail else ""))
    for region in regions:
        (directory / region).mkdir(parents=True, exist_ok=True)
        values = {
            "build": build,
            "environment": name,
            "region": region,
            "broken": bool(fail and region == "west"),
        }
        spec = {
            "chartRef": {"kind": "OCIRepository", "name": "payments-chart", "namespace": source},
            "interval": "2m",
            "timeout": "2m",
            "values": values,
        }
        hr = resource(
            "HelmRelease", "helm.toolkit.fluxcd.io/v2", "payments", spec, "cluster-" + region
        )
        (directory / region / "release.yaml").write_text(json.dumps(hr))
    git_revision = annotation or revision(build)
    result = command(
        "flux",
        "push",
        "artifact",
        f"oci://{write}/{prefix}/payments:2.0.0-{name}",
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
    log("Pushed", name, build, "broken-west" if fail else "good", digest, git_revision)
    return digest


def repository(name, tag, digest=None, chart=False):
    ref = {"tag": tag}
    if digest:
        ref["digest"] = digest
    spec = {
        "url": "oci://" + read + "/" + prefix + "/payments" + ("-chart" if chart else ""),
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
    old = push(1, "initial")
    push(2, "initial")
    for cluster in (2, 1):
        name = "dev" + str(cluster)
        resources = [
            repository("payments-chart", CHART_VERSION, chart=True),
            repository(app + name, "2.0.0-" + name, old if cluster == 1 else None),
        ]
        if cluster == 1:
            resources.append(repository(candidate, "2.0.0-dev1"))
        for region in regions:
            resources.append(
                resource(
                    "Kustomization",
                    "kustomize.toolkit.fluxcd.io/v1",
                    "payments-" + name + "-" + region,
                    {
                        "interval": "2m",
                        "prune": True,
                        "path": "./" + region,
                        "sourceRef": {"kind": "OCIRepository", "name": app + name},
                    },
                )
            )
        log(create(cluster, resources))
    spec = {
        "mode": mode,
        "source": app + "dev2",
        "candidate": candidate,
        "sourceKustomizations": ["payments-dev2-" + x for x in regions],
        "targetKustomizations": ["payments-dev1-" + x for x in regions],
        "soak": "45s",
        "healthyFor": "15s",
        "timeout": "2m",
    }
    log(
        create(
            1, [resource("PromotionPolicy", "promotion.jaredpricedev.io/v1alpha1", target, spec)]
        )
    )
    return old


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


def policy(phase, msg="", digest=None):
    def check():
        state = get(1, "ppol", target).get("status", {})
        cond = state.get("phase", "") + " " + state.get("message", "")
        return state.get("phase") == phase and msg in cond and (
            digest is None or state.get("candidateDigest") == digest
        ), cond

    wait_for("policy", check)


def assert_pin(expected):
    obj = get(1, "ocirepository", target)
    spec = obj["spec"]
    assert spec["ref"]["digest"] == expected and not spec.get("suspend", False), spec
    log("pin confirmed", expected)


def verify(cluster, build, locations=regions):
    def check(region):
        ns = "cluster-" + region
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
        assert receipt["region"] == region and receipt["environment"] == f"dev{cluster}", receipt
        log("Checkout", receipt["receipt"], receipt["pod"], receipt["version"])


def check_promotion(digest, phase, previous, backup):
    def check():
        runs = json.loads(kubectl(1, "get", "promotions", "-ojson"))["items"]
        active = [p for p in runs if p["spec"]["digest"] == digest]
        if not active:
            return False, "waiting for promotion"
        assert len(active) == 1
        p = active[0]
        assert p["spec"]["previousDigest"] == previous
        assert p["spec"]["sourceDigest"] == backup
        state = p.get("status", {})
        actual = state.get("phase")
        if actual in ("Failed", "Superseded", "Verified", "RolledBack") and actual != phase:
            raise AssertionError(f"Expected {phase}, got {state}")
        return actual == phase, str([actual, state.get("message")])

    wait_for("promotion", check, 480)


def run_tests():
    old = bootstrap()
    policy("Current")
    verify(1, "initial")
    verify(2, "initial")

    # Move only the primary tag. The mismatch must leave both deployments alone.
    good = push(1, "release1")
    policy("Waiting", "both builds", good)
    assert_pin(old)
    verify(1, "initial")
    backup = push(2, "release1")
    assert backup != good, "fixtures must have different manifest digests"
    verify(2, "release1")
    policy("Soaking", "", good)
    assert_pin(old)
    check_promotion(good, "Verified", old, backup)
    verify(1, "release1")
    assert_pin(good)

    # Same commit, but the dev1 west chart now fails at render time.
    bad = push(1, "release2", True)
    second = push(2, "release2")
    verify(2, "release2")
    check_promotion(bad, "Verifying", good, second)
    assert_pin(bad)

    def broken():
        hr = get(1, "hr", "payments", "cluster-west")
        state = str(
            [
                (c["type"], c["status"], c["reason"])
                for c in hr.get("status", {}).get("conditions", [])
            ]
        )
        return hr["spec"]["values"]["broken"] and any(
            c["type"] == "Ready"
            and c["status"] == "False"
            and "deliberate west failure" in c.get("message", "")
            for c in hr.get("status", {}).get("conditions", [])
        ), state

    wait_for("intentional Helm error", broken)
    verify(1, "release2", ["east"])
    assert payments(1, "west")["version"] == "release1", (
        "failed region should keep serving the prior version"
    )
    check_promotion(bad, "RolledBack", good, second)
    assert_pin(good)
    verify(1, "release1")
    policy("Blocked", "already attempted", bad)
    assert_pin(good)
    log("PASS: mismatch, soak, promotion, failure, verified rollback, retry suppression")


if __name__ == "__main__":
    if not __debug__:
        raise RuntimeError("Run the test with Python assertions enabled")
    run_tests()
