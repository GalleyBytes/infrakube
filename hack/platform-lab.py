#!/usr/bin/env python3
"""Provision only the explicitly named, isolated Infrakube local lab."""

import argparse
import base64
import copy
from contextlib import contextmanager
import json
import hashlib
import ipaddress
import os
from pathlib import Path
import secrets
import re
import shutil
import shlex
import subprocess
import sys
import uuid
import tempfile

ROOT = Path(__file__).resolve().parents[1]
LOCAL = ROOT / ".local" / "platform"
NAMESPACES = ("infrakube-lab", "infrakube-catalog", "infrakube-search", "infrakube-argocd")
OWNER = "infrakube-local-lab"
SAMPLE_MODULES = {
    "session-cache": "Short-lived application sessions",
    "catalog-cache": "Product catalog lookup acceleration",
    "search-cache": "Cached search results",
    "rate-limit-store": "Request counter storage",
    "feature-flag-cache": "Cached feature flag lookups",
}
SAMPLE_MODULE_GUIDE = (
    "Use this deployment's Workspace guide for the local exercise. "
    "Product Documentation > Tutorials > Your first infrastructure change describes the general workflow."
)


def command(args, **kwargs):
    return subprocess.run([str(x) for x in args], check=True, **kwargs)


def private_json(path, value):
    descriptor = os.open(path, os.O_CREAT | os.O_TRUNC | os.O_WRONLY, 0o600)
    os.fchmod(descriptor, 0o600)
    with os.fdopen(descriptor, "w") as stream:
        json.dump(value, stream, indent=2)
        stream.write("\n")


def kube(args, *, body=None, capture=False):
    argv = ["kubectl", "--context", ARGS.context, *args]
    return command(argv, input=json.dumps(body).encode() if body else None,
                   stdout=subprocess.PIPE if capture else None)


def apply(value):
    kube(["apply", "-f", "-"], body=value)


def secret(namespace, name, data):
    apply({"apiVersion": "v1", "kind": "Secret",
           "metadata": {"name": name, "namespace": namespace, "labels": {"infrakube.io/lab": OWNER}},
           "type": "Opaque",
           "data": {key: base64.b64encode(value.encode()).decode() for key, value in data.items()}})


def configmap(namespace, name, data):
    apply({"apiVersion": "v1", "kind": "ConfigMap",
           "metadata": {"name": name, "namespace": namespace, "labels": {"infrakube.io/lab": OWNER}},
           "data": data})

def network_policy(namespace, name, selector, *, ingress=None, egress=None):
    spec = {"podSelector": selector, "policyTypes": []}
    if ingress is not None:
        spec["policyTypes"].append("Ingress")
        spec["ingress"] = ingress
    if egress is not None:
        spec["policyTypes"].append("Egress")
        spec["egress"] = egress
    apply({"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy",
           "metadata": {"name": name, "namespace": namespace}, "spec": spec})


def host_database_cidr():
    try:
        address = ipaddress.ip_network(ARGS.database_egress_cidr, strict=True)
    except ValueError as error:
        raise RuntimeError("Host database mode requires --database-egress-cidr with one private gateway IP/CIDR.") from error
    if address.prefixlen != address.max_prefixlen or not address.is_private:
        raise RuntimeError("Host database egress must name one private Docker gateway address.")
    return str(address)


def network_boundaries():
    dns = {"to": [{"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "kube-system"}},
                   "podSelector": {"matchLabels": {"k8s-app": "kube-dns"}}}],
           "ports": [{"port": 53, "protocol": protocol} for protocol in ("UDP", "TCP")]}
    for namespace in NAMESPACES:
        network_policy(namespace, "infrakube-default-deny", {}, ingress=[], egress=[])
        network_policy(namespace, "infrakube-dns", {}, egress=[dns])
    for namespace in NAMESPACES[1:3]:
        database_egress = []
        if ARGS.host_database:
            database_egress = [{"to": [{"ipBlock": {"cidr": host_database_cidr()}}],
                                "ports": [{"port": 15432}]}]
        network_policy(namespace, "infrakube-worker-egress",
                       {"matchLabels": {"app.kubernetes.io/name": "infrakube-worker"}},
                       egress=[
                           {"ports": [{"port": 443}, {"port": 6443}]},
                           {"to": [{"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "infrakube-lab"}},
                                    "podSelector": {"matchLabels": {"app": "infrakube-postgres"}}}],
                            "ports": [{"port": 5432}]}] + database_egress)
        network_policy(namespace, "cache-consumer-egress", {"matchLabels": {"app": "catalog-consumer"}},
                       egress=[{"to": [{"podSelector": {}}], "ports": [{"port": 6379}]}])
        network_policy(namespace, "cache-consumer-ingress", {},
                       ingress=[{"from": [{"podSelector": {"matchLabels": {"app": "catalog-consumer"}}}],
                                 "ports": [{"port": 6379}]}])
    network_policy("infrakube-lab", "infrakube-database-ingress",
                   {"matchLabels": {"app": "infrakube-postgres"}},
                   ingress=[{"from": [{"namespaceSelector": {"matchLabels": {"infrakube.io/lab": OWNER}},
                                       "podSelector": {"matchLabels": {"app.kubernetes.io/name": "infrakube-worker"}}}],
                             "ports": [{"port": 5432}]}])
    for namespace in ("infrakube-lab", "infrakube-argocd"):
        network_policy("infrakube-lab", "infrakube-services-from-" + namespace, {},
                       ingress=[{"from": [{"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": namespace}}}],
                                 "ports": [{"port": 8080}, {"port": 9090}]}])
    network_policy("infrakube-lab", "infrakube-prometheus-scrape", {},
                   egress=[{"to": [{"podSelector": {}}], "ports": [{"port": 8080}]}])
    network_policy("infrakube-argocd", "infrakube-argocd-egress", {},
                   egress=[
                       {"to": [{"podSelector": {}}]},
                       {"ports": [{"port": 443}, {"port": 6443}]},
                       {"to": [{"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "infrakube-lab"}}}],
                        "ports": [{"port": 8080}]}])
    network_policy("infrakube-argocd", "infrakube-argocd-internal", {},
                   ingress=[{"from": [{"podSelector": {}}]}])


def credentials():
    LOCAL.mkdir(parents=True, exist_ok=True, mode=0o700)
    os.chmod(LOCAL, 0o700)
    path = LOCAL / "credentials.json"
    if path.exists():
        value = json.loads(path.read_text())
    else:
        value = {"database": secrets.token_urlsafe(32), "databaseAdmin": secrets.token_urlsafe(32),
                 "artifactKey": base64.b64encode(secrets.token_bytes(32)).decode(),
                 "users": {name: secrets.token_urlsafe(18) for name in ("alice", "bob", "viewer", "admin", "outsider")},
                 "cachePasswords": {ns: secrets.token_urlsafe(24) for ns in NAMESPACES[1:3]}}
    value.setdefault("workerPasswords", {ns: secrets.token_urlsafe(32) for ns in NAMESPACES[1:3]})
    private_json(path, value)
    return value


def publish_workspace(config):
    binary = "infractl"
    client = binary
    module = config["execution"]["modules"]["redis"]
    module.update({
        "source": {"kind": "local-checkout", "location": "examples/platform/redis",
                   "revision": "Administrator-approved local working tree, not a published Git release",
                   "description": "The host control plane checks this module's content digest; the same approved source is mounted from the curated catalog into execution workers."},
        "publicSourceFiles": ["main.tf"],
        "documentation": (
            "Local authenticated Redis module, release v1.0.0.\n\n"
            "Creates exactly three namespaced Kubernetes resources: a Redis Deployment, a Service on port 6379, and a ConfigMap with connection and sizing references. "
            "This is not a cloud-managed Redis offering. Redis data is deliberately ephemeral in this lab; append-only persistence and disk snapshots are disabled.\n\n"
            "Configurable input: node_size = cache.local.small (16Mi container request, 8mb Redis maxmemory) or cache.local.medium (32Mi request, 16mb maxmemory). "
            "The platform injects stack_name, namespace, team and environment; callers cannot override these identity inputs. CPU request is 10m, memory limit is 64Mi, and eviction uses allkeys-lru.\n\n"
            "The Redis password is read through the namespace-local cache-auth Secret, key password. Only that reference appears in the source; secret values are not published. "
            "The workload has no mounted Kubernetes API token, runs non-root with a read-only root filesystem, drops Linux capabilities and uses RuntimeDefault seccomp. "
            "The TCP readiness probe checks that the port accepts connections; the Argo PostSync smoke test separately verifies authenticated PING.\n\n"
            "Provider: hashicorp/kubernetes 2.38.0 with engine-specific checked-in lockfiles. Both Terraform and OpenTofu are exercised in the local lifecycle acceptance. "
            "The source preview below is explicitly published by the lab administrator, not arbitrary filesystem browsing. The files are currently local and must not be assumed available at a GitHub file URL."
        ),
    })
    for name in SAMPLE_MODULES:
        sample = config["execution"]["modules"].get(name)
        if sample and "documentation" in sample:
            sample["documentation"] = sample["documentation"].replace(
                "Start with Documentation > Tutorials > Lab walkthrough.", SAMPLE_MODULE_GUIDE)
    config["workspace"] = {
        "title": "Local platform lab", "mode": "development",
        "description": (
            "This is a working local proof of concept: two real Redis stacks, an Argo-rendered Catalog stack and a directly applied Search stack, "
            "using real OpenTofu and Terraform workers in borrowed Docker Desktop Kubernetes. No paid cloud service is provisioned. "
            "Choose a stack, inspect its Manifest tab, review its current run, and use CLI or TUI with your own signed-in identity. "
            "Source changes are made outside this read/review dashboard; this is not a browser filesystem editor."
        ),
        "locations": [
            {"label": "Project repository", "location": "GalleyBytes/infrakube", "url": "https://github.com/GalleyBytes/infrakube",
             "description": "Project repository only. New lab files are local and uncommitted; they are not published Git files."},
            {"label": "Lab manifest examples", "location": "examples/platform/",
             "description": "Paths are relative to an Infrakube checkout on your computer, not the server's filesystem. This lab is not Git-backed; use the Manifest tab to inspect current desired YAML and ownership."},
        ],
        "workflow": [
            {"title": "Open a stack", "description": "Filter the fleet by team or environment. Open Catalog for the Argo/OpenTofu flow or Search for the directly applied Terraform flow. Each stack has a separate shareable page."},
            {"title": "Find the declared source", "description": "The Manifest tab shows current Kubernetes desired YAML, repository-relative example paths, and whether Argo or direct manifest application owns the change. A module link opens its actual published HCL."},
            {"title": "Lab exercise: prepare independent identities", "description": "For this deployment only, use Admin as the Search operator and Bob as its independent reviewer. Alice operates Catalog, Viewer reads Catalog and Outsider has no stack access. Obtain credentials privately from the lab administrator; these accounts and services are not product defaults."},
            {"title": "Change the source outside the dashboard", "description": "Catalog's live lab values belong to the Argo Application Helm parameters; editing chart defaults alone does not update the packaged local chart. Search's example YAML is a starting point and may differ from live values. Inspect the live manifest before editing and applying."},
            {"title": "Lab exercise: resize Search", "description": "Record Search's current inputs.node_size, then change it between cache.local.small and cache.local.medium through its directly managed manifest. Keep the module/release unchanged. Review the resulting Terraform plan as Admin and select Request review; sign in separately as Bob to approve that exact plan. Stop for unexpected deletes, replacements or unrelated changes. Do not patch the Argo-owned Catalog Stack."},
            {"title": "Review the exact saved plan", "description": "Policy checks the saved plan. Independent approval is the default; scoped administrators and configured module/environment exceptions may self-approve. Approval always binds to that exact plan."},
            {"title": "Verify or troubleshoot", "description": "Read the selected run, changes and structured execution logs. Monitoring is synthetic local Prometheus. Product AI is suspended pending scope and context review."},
            {"title": "Lab exercise: inspect and restore", "description": "After Succeeded, check Detect drift from the latest run; it should report no changes without applying anything. Inspect older plans/logs, then restore the recorded size through the same source and complete a fresh review/apply cycle. Keep state volumes and history. Extra catalog entries share Redis source, consume no workload resources when unused and need explicit global allowlisting before selection; they are not shipped platform modules."},
        ],
        "clients": {"binary": binary, "commands": [
            {"label": "Build both clients", "command": 'go build -o ./bin/infractl ./cmd/infractl && export PATH="$PWD/bin:$PATH"',
             "description": "Run from an Infrakube source checkout on your own computer with Go installed. The resulting executable provides both the CLI and TUI."},
            {"label": "Configure this loopback lab", "command": f"{client} configure --url http://127.0.0.1:18080 --issuer http://127.0.0.1:15556/realms/infrakube --client-id infrakube --allow-http",
             "description": "One-time setup only for a computer where these lab ports are reachable locally, such as the lab host or an explicitly configured local tunnel. Remote installations need reachable HTTPS origins and administrator-provided CA certificates; see the client documentation. Existing settings are not overwritten."},
            {"label": "Log in through real OIDC", "command": f"{client} login --open",
             "description": "After configuring your own client, complete device authorization in the browser. Browser dashboard cookies are not CLI tokens."},
            {"label": "See your fleet", "command": f"{client} stacks list"},
            {"label": "Inspect Catalog", "command": f"{client} stacks get catalog-cache"},
            {"label": "Launch the interactive TUI", "command": f"{client} tui",
             "description": "Requires a real terminal, at least 52x18. Missing or expired credentials show sign-in: Enter starts device authorization, o opens the browser, Esc cancels. : or Ctrl-K opens fuzzy commands; ? shows shortcuts. / searches, t/e filter team/environment, f clears filters, n/N page, Enter opens, Left/Right move between navigation and main panels, Tab cycles visible panels, g m opens modules. A Workspace divider separates selectable actions from shortcut reference. Underlined c/r/C/l/s select context/run/Changes/logs/current source; in Changes, j/k select resources, Enter focuses the bordered detail panel below, Up/Down scrolls its values, and Esc or b returns to resource selection. PgUp/PgDn also scroll detail. [ and ] browse read-only history, L returns to latest, b returns. The last successful refresh time is at the bottom right. Quit with :q then Enter or two consecutive Ctrl-C presses within two seconds. Actions require a separate explicit confirmation."},
            {"label": "Admin audit as JSON", "command": f"{client} --json audit --stack catalog-cache",
             "description": "Administrator role required. Ordinary operators, approvers and viewers cannot access raw audit evidence."},
        ]},
        "limitations": [],
        "architectureURL": "/diagram/index.html",
    }
    config["stackSources"] = {
        "catalog-cache": {
            "repository": {"label": "Project repository", "kind": "project-repository",
                           "location": "GalleyBytes/infrakube", "url": "https://github.com/GalleyBytes/infrakube",
                           "description": "Project repository only. These local lab files have not been committed or published there; this is not a Git-backed manifest deployment."},
            "summary": (
                "Local Argo Application Helm parameters control this Stack; checkout edits alone do not update the packaged chart. Not Git-backed."
            ),
            "locations": [
                {"label": "Stack and consumer template", "kind": "local-helm-template", "location": "examples/platform/chart/templates/stack.yaml",
                 "description": "Repository-relative path to the template used when the local chart fixture is packaged; contains the Stack, consumer Deployment and PostSync authenticated smoke check. This file is not published in Git yet."},
                {"label": "Chart default values", "location": "examples/platform/chart/values.yaml",
                 "description": "Repository-relative path, defaults only. The live Argo Application can override these; editing this file does not automatically repackage or sync the chart."},
                {"label": "Live desired source", "kind": "kubernetes", "location": "Application/catalog-cache in namespace infrakube-argocd",
                 "description": "Inspect spec.source.helm.parameters for live nodeSize and environment settings. Kubernetes access uses your own kubeconfig, not your dashboard browser login."},
            ],
            "actions": [
                {"label": "Inspect live Stack", "command": "kubectl -n infrakube-catalog get stack.platform.infrakube.io catalog-cache -o yaml",
                 "description": "Read-only; requires your own Kubernetes permission."},
                {"label": "Inspect Argo source and overrides", "command": "kubectl -n infrakube-argocd get application catalog-cache -o yaml",
                 "description": "Read spec.source.helm.parameters before changing a size. Argo is configured against a local chart fixture, not a Git repository."},
                {"label": "Open this stack in CLI", "command": f"{client} stacks get catalog-cache"},
                {"label": "Open interactive fleet", "command": f"{client} tui"},
            ],
        },
        "search-cache": {
            "repository": {"label": "Project repository", "kind": "project-repository",
                           "location": "GalleyBytes/infrakube", "url": "https://github.com/GalleyBytes/infrakube",
                           "description": "Project repository only. The lab manifest is currently an uncommitted local file, not a file available through this GitHub link."},
            "summary": (
                "Direct Kubernetes manifest, not Argo-managed or Git-backed. Compare the local example with the live YAML before applying."
            ),
            "locations": [
                {"label": "Example manifest", "kind": "local-example", "location": "examples/platform/search-cache.yaml",
                 "description": "Repository-relative path to a local, unpublished example, not a promise that its inputs match the current live Stack. Change inputs.node_size here only after inspecting the current desired configuration."},
                {"label": "Live desired source", "kind": "kubernetes", "location": "Stack/search-cache in namespace infrakube-search",
                 "description": "Applied directly with Kubernetes credentials. The platform automatically plans changes but still requires independent saved-plan approval before apply."},
            ],
            "actions": [
                {"label": "Inspect live desired YAML", "command": "kubectl -n infrakube-search get stack.platform.infrakube.io search-cache -o yaml",
                 "description": "Read-only. Compare with the example before making changes."},
                {"label": "Apply an intentionally edited manifest", "command": "kubectl apply -f examples/platform/search-cache.yaml",
                 "description": "Run from your own checkout after reviewing the file. This changes desired configuration and queues a plan; requires your own Kubernetes access. It does not approve the plan."},
                {"label": "Open this stack in CLI", "command": f"{client} stacks get search-cache"},
                {"label": "Open interactive fleet", "command": f"{client} tui"},
            ],
        },
    }


def refresh_workspace():
    path = LOCAL / "config.json"
    config = json.loads(path.read_text())
    if config.get("development") is not True:
        raise RuntimeError("Workstation source publication is restricted to the explicitly configured development lab")
    if ARGS.image:
        if not re.fullmatch(r"[a-z0-9][a-z0-9._:/-]*@sha256:[0-9a-f]{64}", ARGS.image):
            raise RuntimeError("Host worker image updates require an immutable repository@sha256 digest")
        config["execution"]["image"] = ARGS.image
    publish_workspace(config)
    private_json(path, config)
    print("Published local source/workflow/CLI context updated. Restart the host API to load it; no cluster resources were changed.")


def expand_catalog(config):
    modules = config["execution"]["modules"]
    for name, purpose in SAMPLE_MODULES.items():
        if name in modules:
            raise RuntimeError(f"Refusing to overwrite existing module {name}")
        module = copy.deepcopy(modules["redis"])
        module.update({
            "name": name,
            "description": purpose + " - local Redis tutorial, not a managed cloud service",
            "documentation": (
                f"{purpose}.\n\n"
                "This is a separately registered tutorial module sharing the approved Redis implementation. "
                "It creates the same three namespace-local Kubernetes resources as redis: Deployment, Service and ConfigMap. "
                "The name describes a possible application use, not an implemented session, rate-limit or feature-flag API. "
                "Data is ephemeral; there is no persistence or paid cloud infrastructure.\n\n"
                "Use node_size = cache.local.small or cache.local.medium. Identity inputs are injected by the platform. "
                "Both Terraform and OpenTofu are supported. Each catalog name has independent module policy and delegation. "
                "Registering a module does not allow it under existing global safeguards or migrate any stack to it.\n\n"
                + SAMPLE_MODULE_GUIDE
            ),
        })
        modules[name] = module
    config["workspace"]["description"] += (
        " The expanded catalog also includes five separately governed Redis-based tutorial modules; "
        "they reuse the same implementation and do not create extra workloads until explicitly selected and approved."
    )


def expand_lab():
    path = LOCAL / "config.json"
    config = json.loads(path.read_text())
    if config.get("development") is not True:
        raise RuntimeError("Catalog expansion is restricted to the explicitly configured development lab")
    existing = config["execution"]["modules"]
    present = set(SAMPLE_MODULES).intersection(existing)
    if present:
        if present == set(SAMPLE_MODULES):
            print("Tutorial modules are already registered; no changes made.")
            return
        raise RuntimeError("Partial tutorial catalog exists; refusing to overwrite registered modules")
    publish_workspace(config)
    expand_catalog(config)
    updates = []
    for namespace in NAMESPACES[1:3]:
        current = json.loads(kube(["get", "namespace", namespace, "-o", "json"], capture=True).stdout)
        if current["metadata"].get("labels", {}).get("infrakube.io/lab") != OWNER:
            raise RuntimeError(f"Refusing to change namespace not owned by this lab: {namespace}")
        jobs = json.loads(kube(["get", "jobs", "-n", namespace, "-l",
                               "app.kubernetes.io/name=infrakube-worker", "-o", "json"], capture=True).stdout)
        if any(job.get("status", {}).get("active", 0) for job in jobs["items"]):
            raise RuntimeError("Wait for active lab workers to finish before expanding the catalog")
        document = json.loads(kube(["get", "configmap", "infrakube-config", "-n", namespace,
                                    "-o", "json"], capture=True).stdout)
        worker = json.loads(document["data"]["config.json"])
        for name in SAMPLE_MODULES:
            entry = {
                key: value for key, value in config["execution"]["modules"][name].items()
                if key not in ("source", "documentation", "publicSourceFiles")
            }
            entry["directory"] = "/catalog"
            if name in worker["execution"]["modules"] and worker["execution"]["modules"][name] != entry:
                raise RuntimeError(f"Refusing to overwrite existing worker module {name}")
            worker["execution"]["modules"][name] = entry
        document["data"]["config.json"] = json.dumps(worker)
        updates.append(document)
    for document in updates:
        kube(["replace", "-f", "-"], body=document)
    private_json(path, config)
    print("Registered five Redis-based tutorial modules in the host and both worker catalogs.")
    print("Existing stacks, state, secrets, access and persisted policies were not changed.")
    print("Restart the host API, then open /guide for local exercises. Enable any new module explicitly in Administration before using it.")


def configuration():
    previous = LOCAL / "config.json"
    image = ARGS.image
    if not image and previous.exists():
        image = json.loads(previous.read_text())["execution"]["image"]
    image = image or "infrakube-platform:local"
    modules = {
        "redis": {"name": "redis", "release": "v1.0.0", "directory": str(ROOT / "examples/platform/redis"),
                  "description": "Authenticated local Redis simulation, not a cloud managed service",
                  "engines": ["terraform", "tofu"],
                  "lockFiles": {"tofu": ".tofu.lock.hcl"},
                  "inputs": {"stack_name": "", "namespace": "", "team": "", "environment": "",
                             "node_size": "cache.local.small"},
                  "publicAttributes": ["metadata", "data", "spec"]}}
    bindings = [
        {"Group": "platform-admins", "Role": "admin", "Teams": ["*"], "Namespaces": ["*"]},
        {"Group": "catalog-operators", "Role": "operator", "Teams": ["catalog"], "Namespaces": ["infrakube-catalog"]},
        {"Group": "catalog-approvers", "Role": "approver", "Teams": ["catalog", "search"],
         "Namespaces": ["infrakube-catalog", "infrakube-search"]},
        {"Group": "catalog-viewers", "Role": "viewer", "Teams": ["catalog"], "Namespaces": ["infrakube-catalog"]},
    ]
    config = {
        "listen": "127.0.0.1:18080", "development": True, "tlsCert": "", "tlsKey": "",
        "execution": {
            "namespace": "infrakube-lab", "image": image,
            "serviceAccount": "infrakube-worker", "volumeClaim": "infrakube-state",
            "configMap": "infrakube-config", "secret": "infrakube-worker",
            "dataDirectory": "/data", "modules": modules,
            "enginePaths": {"terraform": "/usr/local/bin/terraform", "tofu": "/usr/local/bin/tofu"},
            "engineVersions": {"terraform": "1.17.3", "tofu": "1.13.11"},
            "timeoutSeconds": 300, "approvalTTLMinutes": 30, "separateApprover": True,
            "maxConcurrentRuns": 1,
            "nodeSelector": {"kubernetes.io/hostname": ARGS.node},
            "workerDatabaseRoles": {ns: worker_database_role(ns) for ns in NAMESPACES[1:3]},
            "destinations": {
                "infrakube-catalog": {"environment": "production", "account": "local-simulation", "region": "docker-desktop"},
                "infrakube-search": {"environment": "staging", "account": "local-simulation", "region": "docker-desktop"}},
            "tenants": {"infrakube-catalog": "catalog", "infrakube-search": "search"}},
        "access": {"Issuer": "http://127.0.0.1:15556/realms/infrakube", "ClientID": "infrakube",
                   "RedirectURL": "http://127.0.0.1:18080/auth/callback", "GroupsClaim": "groups",
                   "AllowInsecureLoopback": True, "Bindings": bindings},
        "policy": {"AllowedEngines": ["terraform", "tofu"], "AllowedModules": ["redis"],
                   "MaxChanges": 8, "AllowDeletes": False, "AllowReplacements": False},
        "integrations": {
            "Metrics": {"Enabled": True, "Provider": "prometheus",
                        "Source": "synthetic-local-prometheus",
                        "Endpoint": "http://127.0.0.1:15590", "AllowLocalHTTP": True,
                        "Templates": [{"ID": "cache-memory",
                                       "Scope": {"stack": "catalog-cache", "team": "catalog", "environment": "production"},
                                       "Query": 'infrakube_demo_cache_memory_ratio{stack="{{stack}}",team="{{team}}",environment="{{environment}}"}',
                                       "TimestampQuery": 'timestamp(infrakube_demo_cache_memory_ratio{stack="{{stack}}",team="{{team}}",environment="{{environment}}"})'}]},
            "AI": {"Enabled": False, "AllowDataEgress": False,
                   "Purposes": {"sizing": False, "plan-review": False, "troubleshooting": False}}}}
    publish_workspace(config)
    expand_catalog(config)
    config["policy"]["AllowedModules"] = list(config["execution"]["modules"])
    return config


def fixture(config):
    directory = LOCAL / "charts"
    directory.mkdir(mode=0o700, exist_ok=True)
    command(["helm", "package", ROOT / "examples/platform/chart", "--destination", directory],
            stdout=subprocess.DEVNULL)
    command(["helm", "repo", "index", directory,
             "--url", "http://fixture.infrakube-lab.svc.cluster.local:8080/charts"])
    files = {path.name: base64.b64encode(path.read_bytes()).decode()
             for path in directory.iterdir() if path.name == "index.yaml" or path.suffix == ".tgz"}
    apply({"apiVersion": "v1", "kind": "ConfigMap",
           "metadata": {"name": "infrakube-demo-chart", "namespace": "infrakube-lab",
                        "labels": {"infrakube.io/lab": OWNER}},
           "binaryData": files})
    objects = kube(["create", "--dry-run=client", "-f",
                    ROOT / "deploy/platform/lab-fixture.yaml", "-o", "json"], capture=True).stdout.decode().strip()
    decoder = json.JSONDecoder()
    while objects:
        obj, end = decoder.raw_decode(objects)
        objects = objects[end:].lstrip()
        if obj["kind"] == "Deployment":
            spec = obj["spec"]["template"]["spec"]
            spec["containers"][0]["image"] = config["execution"]["image"]
            spec["nodeSelector"] = config["execution"]["nodeSelector"]
        apply(obj)
    kube(["rollout", "status", "deployment/fixture", "-n", "infrakube-lab", "--timeout=90s"])


def provision():
    creds = credentials()
    if ARGS.host_database:
        host_database_cidr()
        prepare_host_database(creds)
    for namespace in NAMESPACES:
        current = kube(["get", "namespace", namespace, "--ignore-not-found", "-o", "json"], capture=True).stdout
        if current:
            labels = json.loads(current)["metadata"].get("labels", {})
            if labels.get("infrakube.io/lab") != OWNER:
                raise RuntimeError(f"Refusing to take ownership of existing namespace {namespace}")
        apply({"apiVersion": "v1", "kind": "Namespace",
               "metadata": {"name": namespace, "labels": {"infrakube.io/lab": OWNER,
                            "pod-security.kubernetes.io/enforce": "restricted"}}})
    secret("infrakube-lab", "infrakube-lab-database", {"adminPassword": creds["databaseAdmin"]})
    secret("infrakube-lab", "infrakube-lab-database-init", {
        "01-init.sql": f"CREATE USER infrakube WITH PASSWORD '{creds['database']}';\nCREATE DATABASE infrakube OWNER infrakube;\n"})
    membership = {"alice": ["catalog-operators"], "bob": ["catalog-approvers"],
                  "viewer": ["catalog-viewers"], "admin": ["platform-admins"], "outsider": []}
    realm = {
        "realm": "infrakube", "enabled": True, "sslRequired": "none",
        "accessTokenLifespan": 1200,
        "registrationAllowed": False, "resetPasswordAllowed": False,
        "bruteForceProtected": True, "failureFactor": 5, "waitIncrementSeconds": 60,
        "groups": [{"name": group} for group in ("catalog-operators", "catalog-approvers", "catalog-viewers", "platform-admins")],
        "clientScopes": [
            {"name": "profile", "protocol": "openid-connect",
             "protocolMappers": [{"name": "username", "protocol": "openid-connect",
                                  "protocolMapper": "oidc-usermodel-property-mapper",
                                  "config": {"user.attribute": "username", "claim.name": "preferred_username",
                                             "jsonType.label": "String", "id.token.claim": "true",
                                             "access.token.claim": "true", "userinfo.token.claim": "true"}}]},
            {"name": "email", "protocol": "openid-connect",
             "protocolMappers": [{"name": "email", "protocol": "openid-connect",
                                  "protocolMapper": "oidc-usermodel-property-mapper",
                                  "config": {"user.attribute": "email", "claim.name": "email",
                                             "jsonType.label": "String", "id.token.claim": "true",
                                             "access.token.claim": "true", "userinfo.token.claim": "true"}},
                                 {"name": "email verified", "protocol": "openid-connect",
                                  "protocolMapper": "oidc-usermodel-property-mapper",
                                  "config": {"user.attribute": "emailVerified", "claim.name": "email_verified",
                                             "jsonType.label": "boolean", "id.token.claim": "true",
                                             "access.token.claim": "true", "userinfo.token.claim": "true"}}]},
            {"name": "groups", "protocol": "openid-connect", "attributes": {"include.in.token.scope": "true"},
                          "protocolMappers": [{"name": "enterprise-groups", "protocol": "openid-connect",
                                               "protocolMapper": "oidc-group-membership-mapper",
                                               "config": {"claim.name": "groups", "full.path": "false",
                                                          "id.token.claim": "true", "access.token.claim": "true",
                                                          "userinfo.token.claim": "true"}}]}],
        "clients": [{"clientId": "infrakube", "enabled": True, "publicClient": True,
                     "standardFlowEnabled": True, "directAccessGrantsEnabled": False,
                     "defaultClientScopes": ["profile", "email", "groups"],
                     "redirectUris": ["http://127.0.0.1:18080/auth/callback", "http://127.0.0.1:18888/callback"],
                     "webOrigins": ["http://127.0.0.1:18080"],
                     "attributes": {"pkce.code.challenge.method": "S256", "oauth2.device.authorization.grant.enabled": "true"},
                     "protocolMappers": [{"name": "enterprise-groups", "protocol": "openid-connect",
                                          "protocolMapper": "oidc-group-membership-mapper",
                                          "config": {"claim.name": "groups", "full.path": "false",
                                                     "id.token.claim": "true", "access.token.claim": "true",
                                                     "userinfo.token.claim": "true"}}]}],
        "users": [{"id": str(uuid.uuid5(uuid.NAMESPACE_URL, "infrakube-local-lab:" + name)),
                   "username": name, "email": name + "@local.invalid", "emailVerified": True,
                   "enabled": True, "firstName": name.capitalize(), "lastName": "Local Lab",
                   "groups": membership[name], "requiredActions": [],
                   "credentials": [{"type": "password", "value": password, "temporary": False}]}
                  for name, password in creds["users"].items()]}
    argo_client = copy.deepcopy(realm["clients"][0])
    argo_client.update({"clientId": "infrakube-argocd", "redirectUris": ["https://127.0.0.1:18443/auth/callback"],
                        "webOrigins": ["https://127.0.0.1:18443"]})
    realm["clients"].append(argo_client)
    secret("infrakube-lab", "infrakube-lab-realm", {"infrakube-realm.json": json.dumps(realm)})
    config = configuration()
    private_json(LOCAL / "config.json", config)
    private_json(LOCAL / "lab-mode.json", {"hostDatabase": ARGS.host_database})
    worker = copy.deepcopy(config)
    worker.pop("workspace", None)
    worker.pop("stackSources", None)
    for module in worker["execution"]["modules"].values():
        for field in ("source", "documentation", "publicSourceFiles"):
            module.pop(field, None)
    for module in worker["execution"]["modules"].values():
        module["directory"] = "/catalog"
    catalog = {path.name: path.read_text() for path in (ROOT / "examples/platform/redis").iterdir()
               if path.is_file() and (path.suffix == ".tf" or path.name in (".terraform.lock.hcl", ".tofu.lock.hcl"))}
    for namespace in NAMESPACES[1:3]:
        configmap(namespace, "infrakube-config", {"config.json": json.dumps(worker)})
        configmap(namespace, "infrakube-catalog", catalog)
        secret(namespace, "infrakube-worker", {
            "INFRAKUBE_DATABASE_URL": (
                f"postgres://{worker_database_role(namespace)}:{creds['workerPasswords'][namespace]}@host.docker.internal:15432/infrakube?sslmode=disable"
                if ARGS.host_database else
                f"postgres://{worker_database_role(namespace)}:{creds['workerPasswords'][namespace]}@postgres.infrakube-lab.svc.cluster.local:5432/infrakube?sslmode=disable"),
            "INFRAKUBE_ARTIFACT_KEY": creds["artifactKey"]})
        secret(namespace, "cache-auth", {"password": creds["cachePasswords"][namespace]})
        apply({"apiVersion": "v1", "kind": "ServiceAccount",
               "metadata": {"name": "infrakube-worker", "namespace": namespace}})
        apply({"apiVersion": "v1", "kind": "PersistentVolumeClaim",
               "metadata": {"name": "infrakube-state", "namespace": namespace},
               "spec": {"accessModes": ["ReadWriteOnce"], "resources": {"requests": {"storage": "256Mi"}}}})
        apply({"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role",
               "metadata": {"name": "infrakube-worker", "namespace": namespace},
               "rules": [{"apiGroups": ["apps"], "resources": ["deployments"], "verbs": ["get", "list", "watch", "create", "update", "patch", "delete"]},
                         {"apiGroups": [""], "resources": ["configmaps", "services"], "verbs": ["get", "list", "watch", "create", "update", "patch", "delete"]}]})
        apply({"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding",
               "metadata": {"name": "infrakube-worker", "namespace": namespace},
               "subjects": [{"kind": "ServiceAccount", "name": "infrakube-worker", "namespace": namespace}],
               "roleRef": {"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "infrakube-worker"}})
    kube(["apply", "-f", ROOT / "deploy/platform/stack-crd.yaml"])
    kube(["apply", "-f", ROOT / "deploy/platform/lab-services.yaml"])
    if ARGS.host_database:
        kube(["scale", "deployment/postgres", "-n", "infrakube-lab", "--replicas=0"])
    else:
        kube(["rollout", "status", "deployment/postgres", "-n", "infrakube-lab", "--timeout=120s"])
        command(["kubectl", "--context", ARGS.context, "-n", "infrakube-lab", "exec", "-i", "deployment/postgres",
                 "--", "psql", "-U", "postgres", "-d", "infrakube", "-v", "ON_ERROR_STOP=1"],
                input=worker_roles_sql(creds).encode(), stdout=subprocess.DEVNULL)
    for namespace in ("infrakube-catalog",):
        apply({"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role",
               "metadata": {"name": "infrakube-argocd", "namespace": namespace},
               "rules": [
                   {"apiGroups": ["platform.infrakube.io"], "resources": ["stacks"], "verbs": ["get", "list", "watch", "create", "update", "patch"]},
                   {"apiGroups": ["apps"], "resources": ["deployments", "replicasets"], "verbs": ["get", "list", "watch", "create", "update", "patch", "delete"]},
                   {"apiGroups": ["batch"], "resources": ["jobs"], "verbs": ["get", "list", "watch", "create", "update", "patch", "delete"]},
                   {"apiGroups": [""], "resources": ["configmaps"], "verbs": ["get", "list", "watch", "create", "update", "patch", "delete"]},
                   {"apiGroups": [""], "resources": ["pods", "services", "events", "endpoints"], "verbs": ["get", "list", "watch"]},
                   {"apiGroups": ["discovery.k8s.io"], "resources": ["endpointslices"], "verbs": ["get", "list", "watch"]}]})
        apply({"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding",
               "metadata": {"name": "infrakube-argocd", "namespace": namespace},
               "subjects": [{"kind": "ServiceAccount", "name": name, "namespace": "infrakube-argocd"}
                            for name in ("argocd-application-controller", "argocd-server")],
               "roleRef": {"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "infrakube-argocd"}})
    secret("infrakube-argocd", "infrakube-local-cluster", {
        "name": "infrakube-local", "server": "https://kubernetes.default.svc",
        "namespaces": "infrakube-catalog", "clusterResources": "false",
        "config": json.dumps({"tlsClientConfig": {"insecure": False}})})
    kube(["label", "secret", "infrakube-local-cluster", "-n", "infrakube-argocd",
          "argocd.argoproj.io/secret-type=cluster", "--overwrite"])
    network_boundaries()
    fixture(config)
    print("Local-only credentials: .local/platform/credentials.json (mode 0600).")
    print("No cloud credentials, paid resources, existing controllers or unrelated namespaces were changed.")


def platform_environment():
    creds = credentials()
    os.environ["INFRAKUBE_DATABASE_URL"] = f"postgres://infrakube:{creds['database']}@127.0.0.1:15432/infrakube?sslmode=disable"
    os.environ["INFRAKUBE_ARTIFACT_KEY"] = creds["artifactKey"]


def diagnose():
    platform_environment()
    directory = LOCAL / ("diagnostics-" + uuid.uuid4().hex[:12])
    command([ROOT / "bin/infrakube-platform", "diagnostics", "--config", LOCAL / "config.json",
             "--run", ARGS.run, "--directory", directory])
    print(f"Restricted diagnostics saved privately to {directory.relative_to(ROOT)}. Do not publish these files.")


def serve():
    platform_environment()
    result = kube(["config", "view", "--minify", "--flatten", "--raw"], capture=True)
    descriptor = os.open(LOCAL / "kubeconfig", os.O_CREAT | os.O_TRUNC | os.O_WRONLY, 0o600)
    with os.fdopen(descriptor, "wb") as stream:
        stream.write(result.stdout)
    os.environ["KUBECONFIG"] = str(LOCAL / "kubeconfig")
    binary = ROOT / "bin/infrakube-platform"
    command([binary, "migrate", "--config", LOCAL / "config.json"])
    os.execv(binary, [str(binary), "serve", "--config", str(LOCAL / "config.json")])


def database():
    creds = credentials()
    directory = LOCAL / "postgres"
    if not (directory / "PG_VERSION").exists():
        with tempfile.NamedTemporaryFile(dir=LOCAL, mode="w") as password:
            password.write(creds["databaseAdmin"])
            password.flush()
            command(["initdb", "-D", directory, "-U", "infrakube_admin",
                     "--auth-local=scram-sha-256", "--auth-host=scram-sha-256",
                     "--pwfile=" + password.name, "--no-instructions"])
    binary = shutil.which("postgres")
    if not binary:
        raise RuntimeError("Host PostgreSQL is not installed; use the in-cluster database instead.")
    os.execv(binary, [binary, "-D", str(directory), "-h", "127.0.0.1", "-p", "15432",
                     "-k", str(LOCAL), "-c", "shared_buffers=32MB", "-c", "max_connections=30"])


def worker_database_role(namespace):
    return "ik_worker_" + namespace.replace("-", "_")


def worker_roles_sql(creds):
    statements = []
    for namespace in NAMESPACES[1:3]:
        role = worker_database_role(namespace)
        password = creds["workerPasswords"][namespace].replace("'", "''")
        statements.append(f"""DO $$ BEGIN
IF NOT EXISTS(SELECT 1 FROM pg_roles WHERE rolname='{role}') THEN
CREATE ROLE {role} LOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS PASSWORD '{password}';
COMMENT ON ROLE {role} IS '{OWNER}';
ELSIF (SELECT shobj_description(oid,'pg_authid') FROM pg_roles WHERE rolname='{role}') IS DISTINCT FROM '{OWNER}' THEN
RAISE EXCEPTION 'Refusing to reuse a database role not owned by this lab';
END IF; END $$;""")
    return "\n".join(statements)


def prepare_host_database(creds):
    env = dict(os.environ, PGPASSWORD=creds["databaseAdmin"])
    args = ["psql", "-h", "127.0.0.1", "-p", "15432", "-U", "infrakube_admin",
            "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-At"]
    exists = command(args + ["-c", "SELECT 1 FROM pg_roles WHERE rolname='infrakube'"],
                     env=env, stdout=subprocess.PIPE).stdout.strip()
    if not exists:
        password = creds["database"].replace("'", "''")
        command(args, env=env, input=f"CREATE ROLE infrakube LOGIN PASSWORD '{password}';".encode(),
                stdout=subprocess.DEVNULL)
    exists = command(args + ["-c", "SELECT 1 FROM pg_database WHERE datname='infrakube'"],
                     env=env, stdout=subprocess.PIPE).stdout.strip()
    if not exists:
        command(args + ["-c", "CREATE DATABASE infrakube OWNER infrakube"], env=env,
                stdout=subprocess.DEVNULL)
    command(args, env=env, input=worker_roles_sql(creds).encode(), stdout=subprocess.DEVNULL)


def database_client(creds, executable, *args):
    mode = LOCAL / "lab-mode.json"
    if mode.exists() and json.loads(mode.read_text()).get("hostDatabase"):
        return ([executable, "-h", "127.0.0.1", "-p", "15432", "-U", "infrakube", *args],
                dict(os.environ, PGPASSWORD=creds["database"], PGCONNECT_TIMEOUT="5"))
    return (["kubectl", "--context", ARGS.context, "-n", "infrakube-lab", "exec", "-i", "deployment/postgres",
             "--", executable, "-U", "postgres", *args], dict(os.environ))


@contextmanager
def backup_guard(creds):
    args, env = database_client(creds, "psql", "-wXqAt", "-d", "infrakube", "-v", "ON_ERROR_STOP=1")
    process = subprocess.Popen(args, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                               stderr=subprocess.PIPE, text=True)
    try:
        process.stdin.write("""BEGIN;
SET LOCAL lock_timeout='5s';
SET LOCAL statement_timeout='5s';
SET LOCAL idle_in_transaction_session_timeout='300s';
SELECT pg_advisory_xact_lock_shared(76103422);
SELECT CASE WHEN EXISTS(SELECT 1 FROM platform_runs WHERE document->>'status'
IN ('Planning','Applying','Reconciling','Blocked')) THEN 'BUSY' ELSE 'READY' END;
""")
        process.stdin.flush()
        line = process.stdout.readline()
        while line and not line.strip():
            line = process.stdout.readline()
        if not line:
            raise RuntimeError("The metadata database backup guard is unavailable.")
        if line.strip() != "READY":
            raise RuntimeError("Backup requires all workers finished and no unresolved applies.")
        yield
        process.stdin.write("SELECT 'STILL_GUARDED';\n")
        process.stdin.flush()
        if process.stdout.readline().strip() != "STILL_GUARDED":
            raise RuntimeError("Database backup guard was lost; do not treat this export as a complete checkpoint.")
    finally:
        if process.poll() is None:
            try:
                process.communicate("ROLLBACK;\n\\q\n", timeout=10)
            except subprocess.TimeoutExpired as error:
                process.kill()
                process.communicate()
                raise RuntimeError("Backup database guard did not shut down cleanly.") from error


def backup_stack(stack, config, destination):
    namespace, stack_id = stack["namespace"], stack["id"]
    if namespace not in NAMESPACES[1:3] or not re.fullmatch(r"[a-z0-9][a-z0-9-]{0,62}", stack_id):
        raise RuntimeError("Refusing to back up an identity outside the labeled lab.")
    owner = json.loads(kube(["get", "namespace", namespace, "-o", "json"], capture=True).stdout)
    if owner["metadata"].get("labels", {}).get("infrakube.io/lab") != OWNER:
        raise RuntimeError("Refusing to create a backup Job in a namespace not owned by this lab.")
    name = "ik-backup-" + uuid.uuid4().hex[:16]
    execution = config["execution"]
    job = {"apiVersion": "batch/v1", "kind": "Job",
           "metadata": {"name": name, "namespace": namespace, "labels": {"infrakube.io/lab": OWNER}},
           "spec": {"backoffLimit": 0, "activeDeadlineSeconds": 90, "ttlSecondsAfterFinished": 300,
                    "template": {"metadata": {"labels": {"app.kubernetes.io/name": "infrakube-worker"}},
                                 "spec": {
                                     "nodeSelector": execution["nodeSelector"],
                                     "serviceAccountName": execution["serviceAccount"],
                                     "automountServiceAccountToken": False,
                                     "restartPolicy": "Never",
                                     "securityContext": {"runAsNonRoot": True, "runAsUser": 65532, "runAsGroup": 65532,
                                                         "fsGroup": 65532, "seccompProfile": {"type": "RuntimeDefault"}},
                                     "containers": [{
                                         "name": "backup", "image": execution["image"],
                                         "command": ["/bin/sh", "-ec"],
                                         "args": ['umask 077; infrakube-platform backup-state --config=/etc/infrakube/config.json --stack="$STACK_ID" > /tmp/state.enc; base64 /tmp/state.enc'],
                                         "env": [{"name": "STACK_ID", "value": stack_id}],
                                         "envFrom": [{"secretRef": {"name": execution["secret"]}}],
                                         "resources": {"requests": {"cpu": "25m", "memory": "32Mi"},
                                                       "limits": {"cpu": "250m", "memory": "256Mi"}},
                                         "securityContext": {"allowPrivilegeEscalation": False, "readOnlyRootFilesystem": True,
                                                             "capabilities": {"drop": ["ALL"]}},
                                         "volumeMounts": [{"name": "state", "mountPath": execution["dataDirectory"], "readOnly": True},
                                                          {"name": "config", "mountPath": "/etc/infrakube", "readOnly": True},
                                                          {"name": "catalog", "mountPath": "/catalog", "readOnly": True},
                                                          {"name": "tmp", "mountPath": "/tmp"}]}],
                                     "volumes": [{"name": "state", "persistentVolumeClaim": {"claimName": execution["volumeClaim"], "readOnly": True}},
                                                 {"name": "config", "configMap": {"name": execution["configMap"]}},
                                                 {"name": "catalog", "configMap": {"name": "infrakube-catalog"}},
                                                 {"name": "tmp", "emptyDir": {"sizeLimit": "70Mi"}}]}}}}
    apply(job)
    try:
        kube(["wait", "-n", namespace, "job/" + name, "--for=condition=complete", "--timeout=100s"])
        encoded = kube(["logs", "-n", namespace, "job/" + name], capture=True).stdout
        archive = base64.b64decode(b"".join(encoded.split()), validate=True)
        if not archive.startswith(b"IKSTATE1"):
            raise RuntimeError("State backup did not produce an authenticated archive.")
        descriptor = os.open(destination / (namespace + "-" + stack_id + ".ikstate"), os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600)
        with os.fdopen(descriptor, "wb") as stream:
            stream.write(archive)
    finally:
        kube(["delete", "-n", namespace, "job", name, "--wait=true"])


def backup():
    creds = credentials()
    config = json.loads((LOCAL / "config.json").read_text())
    destination = LOCAL / ("backup-" + uuid.uuid4().hex[:12])
    destination.mkdir(mode=0o700)
    with backup_guard(creds):
        args, env = database_client(creds, "psql", "-XAt", "-d", "infrakube", "-v", "ON_ERROR_STOP=1",
                                    "-c", "SELECT json_build_object('id',id,'namespace',document->>'namespace')::text FROM platform_stacks")
        rows = command(args, env=env, stdout=subprocess.PIPE).stdout.decode().splitlines()
        for row in rows:
            backup_stack(json.loads(row), config, destination)
        descriptor = os.open(destination / "metadata.sql", os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600)
        with os.fdopen(descriptor, "wb") as stream:
            args, env = database_client(creds, "pg_dump", "--no-owner", "infrakube")
            command(args, env=env, stdout=stream)
    hashes = {path.name: hashlib.sha256(path.read_bytes()).hexdigest() for path in destination.iterdir()}
    private_json(destination / "complete.json", {"metadata": "metadata.sql", "stacks": len(rows),
                                               "workerImage": config["execution"]["image"], "files": hashes})
    print(f"Metadata and encrypted per-stack state archives saved outside the cluster to {destination.relative_to(ROOT)}.")
    print("Retain credentials.json separately. A backup is complete only when complete.json exists.")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["up", "serve", "backup", "database", "diagnose", "refresh-workspace", "expand-catalog"])
    parser.add_argument("--context", default="k3d-mycluster")
    parser.add_argument("--image", default="", help="Pinned worker image available to the local cluster")
    parser.add_argument("--node", default="k3d-mycluster-server-0", help="Single lab worker node")
    parser.add_argument("--host-database", action="store_true", help="Use the separately started loopback host database")
    parser.add_argument("--database-egress-cidr", default="", help="Exact private Docker host gateway IP/CIDR for host database")
    parser.add_argument("--run", default="", help="Run identity for restricted administrator diagnostics")
    ARGS = parser.parse_args()
    try:
        {"up": provision, "serve": serve, "backup": backup, "database": database, "diagnose": diagnose,
         "refresh-workspace": refresh_workspace, "expand-catalog": expand_lab}[ARGS.action]()
    except (subprocess.CalledProcessError, RuntimeError) as error:
        print(str(error), file=sys.stderr)
        sys.exit(1)
