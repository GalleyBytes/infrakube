#!/usr/bin/env python3
"""Exercise only the labeled local lab, using real OIDC CLI credentials."""

import argparse
import json
import os
from pathlib import Path
import subprocess
import time

ROOT = Path(__file__).resolve().parents[2]
LOCAL = ROOT / ".local/platform"
PARSER = argparse.ArgumentParser(description=__doc__)
PARSER.add_argument("--context", default="k3d-mycluster")
PARSER.add_argument("--url", default="http://127.0.0.1:18080")
ARGS = PARSER.parse_args()
EVIDENCE = []


def command(argv, *, expected_failure=False):
    result = subprocess.run([str(value) for value in argv], cwd=ROOT, capture_output=True, text=True)
    if expected_failure:
        if result.returncode == 0:
            raise RuntimeError("an intentionally unauthorized or invalid operation succeeded")
        return None
    if result.returncode:
        raise RuntimeError(f"{argv[0]} failed: {result.stderr.strip()[:500]}")
    return result.stdout


def kube(*args):
    return command(["kubectl", "--context", ARGS.context, *args])


def cli(user, *args, expected_failure=False):
    output = command([ROOT / "bin/infractl", "--url", ARGS.url, "--allow-http",
                      "--config", LOCAL / f"tokens/{user}.token", "--json", *args],
                     expected_failure=expected_failure)
    return json.loads(output) if output else None


def observe(label, value):
    EVIDENCE.append({"check": label, "result": value})
    print(label + ": " + str(value), flush=True)


def wait_run(user, run_id, expected):
    deadline = time.monotonic() + 330
    previous = None
    while time.monotonic() < deadline:
        run = cli(user, "runs", "get", run_id)
        if run["status"] != previous:
            observe(run_id, run["status"])
            previous = run["status"]
        if run["status"] == expected:
            return run
        if run["status"] in {"Failed", "Denied", "Blocked", "Canceled", "Stale", "Drifted"}:
            raise RuntimeError("run reached " + run["status"] + ": " + run.get("reason", ""))
        time.sleep(3)
    raise RuntimeError("run did not reach " + expected)


def review(user, run, requester=None):
    if run["requestedBy"] == "kubernetes-manifest" and not run.get("reviewRequestedBy"):
        if not requester:
            raise RuntimeError("machine-generated plans require a verified human review requester")
        cli(user, "approve", run["id"], "--digest", run["planDigest"],
            "--reason", "machine principal must not replace a human", expected_failure=True)
        cli(requester, "request-review", run["id"], "--digest", run["planDigest"],
            "--reason", "Request independent review of these exact namespace-local changes")
        cli(requester, "approve", run["id"], "--digest", run["planDigest"],
            "--reason", "same human request and approval must fail", expected_failure=True)
        observe("machine plan requires two distinct verified humans", "passed")
    cli(user, "approve", run["id"], "--digest", run["planDigest"],
        "--reason", "Reviewed the exact local lab plan and its scoped changes")
    finished = wait_run(user, run["id"], "Succeeded")
    if finished["planDigest"] != run["planDigest"]:
        raise RuntimeError("applied plan digest changed")
    return finished


def wait_stack_review(user, name, previous=""):
    deadline = time.monotonic() + 330
    while time.monotonic() < deadline:
        stack = cli(user, "stacks", "get", name)
        if stack.get("latestRun") and stack["latestRun"] != previous:
            return wait_run(user, stack["latestRun"], "AwaitingApproval")
        time.sleep(3)
    raise RuntimeError("manifest did not produce a new review")


def argo_ready():
    kube("-n", "infrakube-argocd", "wait", "application/catalog-cache",
         "--for=jsonpath={.status.health.status}=Healthy", "--timeout=150s")
    kube("-n", "infrakube-argocd", "wait", "application/catalog-cache",
         "--for=jsonpath={.status.operationState.phase}=Succeeded", "--timeout=150s")
    app = json.loads(kube("-n", "infrakube-argocd", "get", "application/catalog-cache", "-o", "json"))
    hooks = app["status"]["operationState"].get("syncResult", {}).get("resources", [])
    if not any(item.get("hookType") == "PostSync" and item.get("hookPhase") == "Succeeded" for item in hooks):
        raise RuntimeError("Argo did not record a successful real PostSync smoke test")
    observe("Argo current-generation health and authenticated PostSync", "Succeeded")


def main():
    for namespace in ("infrakube-lab", "infrakube-catalog", "infrakube-search", "infrakube-argocd"):
        obj = json.loads(kube("get", "namespace", namespace, "-o", "json"))
        if obj["metadata"].get("labels", {}).get("infrakube.io/lab") != "infrakube-local-lab":
            raise RuntimeError("refusing to mutate a namespace not owned by this lab")
    for user in ("alice", "bob", "viewer", "admin", "outsider"):
        if not (LOCAL / f"tokens/{user}.token").exists():
            raise RuntimeError("run the browser/device-login acceptance first")
    if cli("outsider", "stacks", "list"):
        raise RuntimeError("outsider can see a team fleet")
    cli("viewer", "stacks", "get", "catalog-cache")
    cli("bob", "stacks", "get", "catalog-cache")
    cli("outsider", "stacks", "get", "catalog-cache", expected_failure=True)
    cli("viewer", "runs", "create", "--stack", "catalog-cache", "--kind", "plan", expected_failure=True)
    observe("outsider isolation and viewer mutation denial", "passed")

    stack = cli("alice", "stacks", "get", "catalog-cache")
    if stack["status"] == "AwaitingApproval":
        run = cli("alice", "runs", "get", stack["latestRun"])
    elif stack["status"] in {"Planning", "Queued"}:
        run = wait_run("alice", stack["latestRun"], "AwaitingApproval")
    else:
        run = cli("alice", "runs", "create", "--stack", "catalog-cache", "--kind", "plan")
        run = wait_run("alice", run["id"], "AwaitingApproval")
    cli("bob", "approve", run["id"], "--digest", "0" * 64, "--reason", "invalid digest negative test",
        expected_failure=True)
    cli("alice", "approve", run["id"], "--digest", run["planDigest"], "--reason", "operator approval denied",
        expected_failure=True)
    observe("wrong digest and operator approval denial", "passed")
    review("bob", run, "alice")
    argo_ready()

    before = json.loads(kube("-n", "infrakube-catalog", "get", "deployment/catalog-cache", "-o", "json"))
    before_memory = before["spec"]["template"]["spec"]["containers"][0]["resources"]["requests"]["memory"]
    previous = cli("alice", "stacks", "get", "catalog-cache")["latestRun"]
    current_size = json.loads(kube("-n", "infrakube-catalog", "get", "configmap/catalog-cache-configuration",
                                   "-o", "json"))["data"]["node_size"]
    target_size = "cache.local.medium" if current_size == "cache.local.small" else "cache.local.small"
    patch = {"spec": {"source": {"helm": {"parameters": [{"name": "nodeSize", "value": target_size}]}}}}
    kube("-n", "infrakube-argocd", "patch", "application/catalog-cache", "--type=merge", "-p", json.dumps(patch))
    changed = wait_stack_review("alice", "catalog-cache", previous)
    if not any(item["actions"] != ["no-op"] for item in changed["changes"]):
        raise RuntimeError("the resize did not produce real resource changes")
    review("bob", changed, "alice")
    argo_ready()
    after = json.loads(kube("-n", "infrakube-catalog", "get", "deployment/catalog-cache", "-o", "json"))
    after_memory = after["spec"]["template"]["spec"]["containers"][0]["resources"]["requests"]["memory"]
    if before_memory == after_memory:
        raise RuntimeError("real workload memory request did not change")
    observe("OpenTofu real saved-plan resize", before_memory + " -> " + after_memory)

    existing = kube("-n", "infrakube-search", "get", "stack/search-cache", "--ignore-not-found", "-o", "json")
    previous_search = ""
    if existing:
        search_manifest = json.loads(existing)
        previous_search = cli("admin", "stacks", "get", "search-cache")["latestRun"]
        old_size = search_manifest["spec"]["inputs"]["node_size"]
        target = "cache.local.medium" if old_size == "cache.local.small" else "cache.local.small"
        kube("-n", "infrakube-search", "patch", "stack/search-cache", "--type=merge",
             "-p", json.dumps({"spec": {"inputs": {"node_size": target}}}))
    else:
        kube("apply", "-f", ROOT / "examples/platform/search-cache.yaml")
    kube("-n", "infrakube-search", "wait", "stack/search-cache", "--for=jsonpath={.status.phase}", "--timeout=45s")
    search = wait_stack_review("admin", "search-cache", previous_search)
    review("bob", search, "admin")
    kube("-n", "infrakube-search", "rollout", "status", "deployment/search-cache", "--timeout=90s")
    cli("alice", "stacks", "get", "search-cache", expected_failure=True)
    observe("Terraform saved plan and cross-team API isolation", "passed")

    drift = cli("alice", "runs", "create", "--stack", "catalog-cache", "--kind", "drift")
    wait_run("alice", drift["id"], "Succeeded")
    metrics = cli("alice", "metrics", "--stack", "catalog-cache")
    if not metrics["available"] or metrics["source"] != "synthetic-local-prometheus":
        raise RuntimeError("real monitoring connector did not label its synthetic source")
    observe("Prometheus connector provenance", metrics["source"])
    cli("alice", "analyze", "--stack", "catalog-cache", "--purpose", "sizing", expected_failure=True)
    observe("optional AI disabled without breaking human workflows", "passed")
    logs = cli("alice", "logs", changed["id"])
    credentials = json.loads((LOCAL / "credentials.json").read_text())
    public = json.dumps(logs)
    if any(secret in public for secret in credentials["cachePasswords"].values()):
        raise RuntimeError("a credential escaped into public logs")
    observe("structured public execution logs", "no cache credentials")
    report = LOCAL / "lifecycle-report.json"
    descriptor = os.open(report, os.O_CREAT | os.O_TRUNC | os.O_WRONLY, 0o600)
    with os.fdopen(descriptor, "w") as stream:
        json.dump({"checks": EVIDENCE, "url": ARGS.url, "context": ARGS.context}, stream, indent=2)


if __name__ == "__main__":
    main()
