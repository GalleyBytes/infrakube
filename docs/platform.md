# Infrakube platform

The first-party platform runs alongside the legacy Terraform and Tofu controllers without changing their APIs or taking over their resources. `infrakube-platform` provides the authenticated API, embedded dashboard, manifest reconciler and execution scheduler. `infractl` provides the CLI and interactive fleet TUI. Terraform and OpenTofu execute in separate, non-root Kubernetes Jobs. The new API is `platform.infrakube.io/v1alpha1, kind: Stack`.

Open the dashboard Guide for the actual deployment's workflow, source locations and CLI/TUI commands. Stacks and modules have dedicated shareable pages; fleet and run history use server-side pagination. Stack Source views distinguish the current Kubernetes desired manifest from administrator-published workstation examples, Helm templates and live Argo overrides. Audit is an explicitly opened, scoped administrator-only JSON evidence view, not a default fleet panel. See [platform clients](platform-clients.md) for routes and API contracts, or the offline architecture diagram at `/architecture` and its [portable SVG export](platform-architecture.svg).

Configuration readiness means the approved infrastructure change completed and read-only verification found no remaining changes. It is not a claim about application performance, cache utilization or business health; those require separately configured monitoring evidence.

## Trust and deployment boundaries

Stack users select an administrator-approved module release and inputs, not arbitrary executable code, container images, shell commands, credentials or URLs. Modules and providers are trusted executable software: a reviewed catalog, pinned provider checksums, image provenance and a controlled registry/mirror are necessary. Never give an untrusted tenant permission to replace catalog ConfigMaps, create worker Jobs, read worker Secrets, edit policy configuration, edit role bindings or access the metadata database.

The initial isolation model is one stack per namespace, enforced by a database uniqueness constraint and an administrator-owned namespace-to-team map. Each namespace has a distinct worker service-account identity, state PVC and RBAC binding. Existing legacy namespaces and deployments are not modified. The platform API identity is privileged infrastructure and must have access only to the explicitly configured stack namespaces, Jobs, manifests, status and required configuration objects.

The architecture diagram shows a generic in-cluster topology: the HTTP API, manifest controller and scheduler share one service, rather than being separate microservices. Its ServiceAccount needs explicit RoleBindings in the configured namespaces to list/read Stack custom resources, update their status, create/inspect Jobs and inspect worker Pods. Worker ServiceAccounts have separate module-specific resource permissions; a Kubernetes provider acts with that worker identity, not the controller's identity. Namespaced Secret resolution additionally requires an approved reference and a corresponding narrowly scoped Secret `get` grant. Runtime Secrets supply the worker database login and artifact key through Pod environment injection, while the approved catalog ConfigMap is mounted read-only and the state PVC retains native state.

User OIDC authorization, Kubernetes RBAC and provider IAM are separate boundaries. Cloud providers need deployment-configured credentials or workload identity federation: project the required token/files, configure the provider SDK and establish narrowly scoped trust/permissions in the target account. The worker preserves only explicitly supported provider identity environment variables; copying arbitrary credential variables into a Pod does not automatically pass them to the engine. Provider-supported module Secret inputs are another explicit, reviewed path. Infrakube does not automatically create cloud trust, inject federation credentials or certify account-specific permissions; Kubernetes Roles grant no cloud API access.

Workers additionally use separate non-owner PostgreSQL login roles, mapped to one namespace by the API-owned schema. Row-level policies scope stack, run, artifact and audit access; the API migration command installs the configured `workerDatabaseRoles` mappings and grants. Workers reject an accidentally supplied metadata-owner identity. Provision these roles without superuser, role creation, database creation, RLS bypass, inherited privileges or privileged memberships. The API/database owners and reviewed module/provider supply chain remain trusted; Kubernetes Jobs are not a hostile-code sandbox.

Production requires verified HTTPS OIDC, HTTPS for the API, a separately operated PostgreSQL database using verified TLS, encrypted persistent storage, separately protected artifact keys, an approved module/provider supply chain and tested backups. The local lab uses explicitly enabled development transports and synthetic monitoring; it is not a production deployment profile, a compliance certification or an assertion that third-party images have passed vulnerability scans.

## Login and enterprise ACLs

The API validates OIDC discovery, issuer, signature, audience and expiry. It trusts the configured group claim in a verified token, never a request header, email domain or client-supplied actor. Browser login uses authorization code flow with PKCE, state and nonce. The browser receives an opaque HttpOnly, SameSite session cookie, not a token stored in localStorage. Cookie-authenticated mutations require the per-session CSRF token. The CLI uses OIDC device authorization and stores its ID token in a private file.

API rate limits use token buckets, not fixed-window quotas. Authenticated GET/HEAD requests share a per-identity read budget of 30 requests/second with a burst of 120; all other API methods share a separate per-identity budget of 3 requests/second with a burst of 60. Each identity's budgets span its sessions and clients. Before authentication, all `/api/` and `/auth/` traffic also shares a per-connection-peer-IP budget of 30 requests/second with a burst of 120, so clients behind the same reverse proxy or NAT share that outer ceiling. Forwarded-IP headers do not override this key. Exhausted budgets return HTTP 429 with `Retry-After: 1`. These defaults are process-local and are not administrator-configurable; replicas do not share counters.

Configure an enterprise OIDC issuer directly, or use a broker for an identity system that does not issue the required group claims. Entra, Okta and similar providers require explicit application/group-claim configuration. Google account sign-in does not automatically supply Google Workspace group membership; use an appropriately configured enterprise identity broker. Missing groups and Entra group-overage responses do not silently grant access. They deny until the issuer supplies a valid mapped group claim.

The administrator configures exact group names and both team and namespace scopes:

```json
{
  "access": {
    "Issuer": "https://identity.example/realms/platform",
    "ClientID": "infrakube",
    "RedirectURL": "https://infrakube.example/auth/callback",
    "GroupsClaim": "groups",
    "Bindings": [
      {"Group": "catalog-readers", "Role": "viewer", "Teams": ["catalog"], "Namespaces": ["catalog-prod"]},
      {"Group": "catalog-operators", "Role": "operator", "Teams": ["catalog"], "Namespaces": ["catalog-prod"]},
      {"Group": "catalog-approvers", "Role": "approver", "Teams": ["catalog"], "Namespaces": ["catalog-prod"]},
      {"Group": "platform-admins", "Role": "admin", "Teams": ["*"], "Namespaces": ["*"]}
    ]
  }
}
```

Default is deny. Viewer, operator, approver and admin are distinct roles. Administrators may approve their own plans within their assigned scope. Other approvers need a different requester unless a configured self-approval rule matches their enterprise group, module, environment and tenant scope. A self-approval rule does not grant the approver role or automatically approve/apply anything. Optional binding `environments` and `modules` restrict access further; empty optional lists preserve unrestricted legacy scopes, while empty team/namespace lists grant nothing. Changes to identity-provider group membership take effect when tokens/sessions expire or are revoked; browser sessions are currently process-local, so restarting an API instance invalidates its sessions. Deploy a single API instance until shared session storage and coordinated revocation are available.

GitOps creates plans as a machine, not as the person who edited Git. A machine name must not satisfy separation of duties. Under independent review, an authorized operator explicitly requests review of the exact digest through `/api/v1/runs/{id}/request-review`; that verified requester becomes immutable for the run, and a different authorized reviewer approves it. Administrators and policy-authorized self-approvers may approve a machine plan directly: the exact-plan transaction also binds them as its verified requester. This never treats a machine identity as an independent reviewer or guesses the Git commit author's enterprise identity.

An approval seals the verified requester, approver's groups and subject, identity expiry, explicit self-approval mode and authority-configuration digest in an encrypted immutable grant, atomically with the decision and structured audit record. Workers reauthorize that grant against current bindings and approval rules before preparing or applying. Review expiry never extends identity expiry. Changing issuer, client, group claim or any administration revision invalidates existing approval grants; request a fresh plan/approval rather than altering immutable evidence. An IdP-only membership change is bounded by the existing token lifetime, not immediate revocation.

## Policy configuration

Platform administrators manage Access, Approvals and Plan safeguards at `/admin`. The API uses `GET /api/v1/admin/settings` and revision-checked `PUT` with `{revision,bindings,approvalRules,planPolicy}`. Settings persist in PostgreSQL and changes are transactionally audited. Scoped administrators cannot edit global settings or read their global audit records. Deployment-configured bootstrap platform-administrator groups remain protected from removal or scope reduction; new global administrator groups can be added. Settings cannot edit identity-provider membership, register arbitrary module directories, change worker secrets, redirect OPA, or add unregistered environments.

Policies are server-owned settings, not fields submitted with a plan or approval. Initial settings are seeded from deployment configuration by `migrate`; subsequent migrations do not overwrite administrator changes. Workers can read, but cannot update, administration settings. Plan safeguards control registered module/engine allowlists, deletes, replacements, maximum changes and required tags. External OPA configuration remains deployment-managed and is enforced in addition to dashboard safeguards. A policy decision binds the saved-plan digest to a policy digest. Evaluation runs before approval, again at approval, and again before apply. A changed policy, malformed plan, unknown action, failed evaluator or missing evidence blocks execution. API, scheduler and workers all load current settings rather than relying on stale process-local copies.

Each registered module also has an Administration section at `/modules/NAME`. Platform administrators initially delegate exact enterprise owner/editor groups through `GET/PUT /api/v1/modules/NAME/settings`. Owners can edit that module's safeguards and permission groups; editors can edit only safeguards. Neither delegation grants stack read/operate/approve rights, global administration, catalog publishing or self approval. Scoped stack administrators are not automatically module owners. Global administrators retain access even if all delegated groups are removed.

Module policy defaults to `null`, inheriting global safeguards. An explicit local policy is evaluated independently and ANDed with global safeguards and deployment-owned OPA: it cannot relax global engine/module restrictions, deletes, replacements, change limits or required tags. Module allowlists must target exactly the registered module, and local engines must be supported by its catalog entry. Module policies cover that named catalog module across its stacks, not individual releases or transitively invoked Terraform child modules. Per-stack environmental authorization and global self-approval rules remain separate controls.

Module settings have separate persisted revisions and structured `module.configure` audit records. PUT accepts `{revision,globalRevision,ownerGroups,editorGroups,planPolicy}`; stale module or global revisions return HTTP 409. Current delegation is rechecked while holding the global/module settings locks; editors cannot change permission groups. Approval decisions share those revision locks. Policy and permission changes invalidate only this module's sealed approvals, while global changes invalidate all. Workers have SELECT-only module-settings access and revalidate current module authority/policy before apply. Run migrations and update all worker binaries before enabling delegated editing.

```json
{
  "policy": {
    "AllowedEngines": ["terraform", "tofu"],
    "AllowedModules": ["redis"],
    "MaxChanges": 8,
    "AllowDeletes": false,
    "AllowReplacements": false,
    "RequiredTags": {"owner": "catalog"}
  }
}
```

Use required tags only for resource types whose structured plan contains the expected tag fields. A provider-neutral policy cannot infer which fields are tags. For richer rules, configure the optional OPA adapter in `pkg/platform/policy`; the configured bundle digest must correspond to the deployed policy. OPA is a trusted internal policy boundary because evaluation needs the actual sensitive plan. Do not send plan JSON to an arbitrary public evaluator.

Deletion of a Stack never invokes destroy. There is deliberately no shortcut that turns deletion into destruction or bypasses a denied policy. Automated drift runs are read-only and never apply.

## Saved plans, evidence and recovery

Every run binds its stack generation, engine version, approved module contents and inputs. Saved-plan bytes and raw plan JSON are encrypted with AES-256-GCM before being inserted into PostgreSQL. Artifact names are immutable per run. Read-back integrity is checked before review, and the approved plan hash is checked before applying that exact file. A later verification plan is read-only and does not replace the approved plan.

A shared root module may specify different provider lockfiles for each engine using catalog `lockFiles`, for example `{"tofu": ".tofu.lock.hcl"}` with the Terraform lock as the default. The selected, checksummed lock is copied to the engine's canonical `.terraform.lock.hcl` workspace path and initialization always uses `-lockfile=readonly`. Terraform and OpenTofu provider registries can distribute different bytes; their lockfiles must not be silently substituted for one another.

Public diffs expose only explicitly allowlisted module attributes, excluding provider-marked sensitive fields, secret-like nested keys and values containing resolved input secrets. An unsafe nested value suppresses its whole published attribute, including computed values whose provider sensitivity markers were lost. This does not infer arbitrary transformed or provider-generated secrets; trusted catalog owners must still review every public attribute. Arbitrary Terraform/provider output cannot be safely sanitized by a universal regex, so public logs contain structured execution events. Failed command output is encrypted as restricted diagnostic evidence rather than copied to Pod logs, status, metrics or the public API.

An administrator with the metadata-owner database identity and artifact key can use `python3 hack/platform-lab.py diagnose --run=RUN_ID` locally. Export is audited and writes raw provider diagnostics only into a new private directory with mode-0600 files. It is intentionally not an ordinary viewer/operator API, and those files must never be attached to a public issue or submitted to AI without a separate review.

Audit insertion is part of each privileged state transition. The audit table rejects updates, deletions and truncations, and records are hash chained. Database administrators remain a trust boundary: triggers and chains do not provide independently administered WORM retention. Export protected checkpoints and backups outside the hosting cluster, and use external immutable storage where retention requirements demand it.

Workers claim each phase durably before invoking an engine. Kubernetes Jobs have `restartPolicy: Never`, `backoffLimit: 0`, deadlines, resource limits and a read-only root filesystem. A lost apply worker blocks its run instead of replaying it. PostgreSQL execution ownership complements the engine's native state lock; neither an expired lease nor a new Pod proves a cloud operation stopped.

On cancellation, the worker first interrupts the engine and allows ten seconds for checkpointing before terminating it. Restricted failure evidence is persisted using an independent bounded context. A grace period improves the chance of preserving state; it does not prove that the engine, provider or remote operation completed, so an interrupted apply remains blocked.

An administrator recovering a blocked run must first terminate the old writer, revoke its ability to write, investigate the remote operation and state lock, and record those attestations. `/api/v1/runs/{id}/recover` rejects missing attestations and nonterminal old worker Pods. Recovery only inspects: verified completion is recorded without reapplying; known remaining work releases the old run for a fresh plan and approval; an unproven outcome stays blocked. Each recovery inspection stores separate immutable verification evidence keyed by its worker claim, preserving any verification already saved during apply. Never automatically force-unlock state.

## Metrics and suspended AI

Product AI analysis is suspended pending scope and context review. The dashboard has no AI controls and the authorized API returns HTTP 503 without collecting model evidence or invoking an adapter, even when provider configuration enables AI. The following adapter configuration documents retained library capabilities, not an available product feature.

Prometheus-compatible services, including Mimir, and Datadog are optional read-only connectors. Administrators define endpoints, credentials and scoped query templates. A user cannot supply an arbitrary monitoring URL or query. Responses identify source, scope, sample time and freshness. A missing or failed connector does not fabricate utilization or change configuration readiness.

PromQL evaluation time does not prove when its underlying data was sampled. Prometheus templates require an administrator-owned, scoped `TimestampQuery` to establish source time, such as `timestamp(cache_memory_ratio{stack="{{stack}}",team="{{team}}",environment="{{environment}}"})` for a raw metric. The connector reports `EvaluatedAt` separately, and does not invent source freshness when the timestamp evidence is absent or mismatched. Size analysis rejects unknown freshness. For derived expressions, configure evidence that actually represents the underlying data time rather than merely wrapping an aggregation with `timestamp()`.

The AI master switch, data-egress permission and each purpose switch default to off. Supported purposes are `sizing`, `plan-review` and `troubleshooting`. Supported adapters are Amazon Bedrock with the AWS default credential chain and SigV4, Vertex AI with Google application-default credentials, Gemini API keys, Anthropic API keys and OpenAI-compatible endpoints. Explicit endpoint allowlists permit compatible providers without accepting user-supplied URLs.

```json
{
  "integrations": {
    "AI": {
      "Enabled": false,
      "AllowDataEgress": false,
      "Purposes": {"sizing": true, "plan-review": true, "troubleshooting": false},
      "Provider": "bedrock",
      "Model": "ADMIN_SELECTED_SUPPORTED_MODEL_ID",
      "Region": "us-east-1",
      "MaxEvidenceBytes": 16384,
      "MaxOutputTokens": 1024
    }
  }
}
```

Use `APIKey: {"Env": "MODEL_API_KEY"}` or a protected file reference for key-based providers. Do not put keys in a Stack or a client request. AI receives only scoped, bounded, explicitly redacted evidence, never raw state, raw plan JSON, credentials or arbitrary provider logs. Responses require evidence references and assumptions. The model has no shell, approval permission, apply credentials or authority to bypass policy. Human workflows continue when AI is disabled or unavailable. Model availability, IAM and external-provider access require validation in the deploying organization's account; local wire-format tests are not live-provider certification.

Optional `Research` configuration supplies exact, administrator-approved public documentation URLs per module, with a matching `AllowedHosts` list and `PublicDocumentationApproved: true` on each source. Research is off by default and shares the selected AI purpose and egress gates. It does not crawl, follow redirects, accept user URLs or grant the model tools. The fetcher pins public DNS results, bounds bytes and time, and sanitizes fetched documentation before evidence submission. This is bounded documentation retrieval, not unrestricted autonomous internet research.

## Argo CD

Install `deploy/platform/argocd-health.yaml` into the Argo CD instance managing these manifests. It reports healthy only when `status.observedGeneration` and the Ready condition both match the current manifest generation. The example chart puts infrastructure in wave -1, a real cache consumer in wave 0 and an authenticated Redis smoke-test Job in PostSync. PostSync validates the completed sync; it does not prevent initial workload deployment. Selective sync does not execute hooks.

The local lab serves a packaged Helm chart from its read-only fixture service so the demo needs no commits or public repository changes. This is a real Argo Helm source, not a claim that the local checkout has been committed to Git. In production point an Application at a reviewed Git repository or an approved artifact registry, disable unintended pruning and promote configuration through review. Every destination produces its own plan; never transfer a saved plan between environments.

## Local lab

The lab uses only `infrakube-lab`, `infrakube-catalog`, `infrakube-search` and `infrakube-argocd`. The bootstrap refuses to take ownership of an existing namespace without the lab label. It generates distinct user credentials and keys in ignored `.local/platform/credentials.json`, mode 0600. These are local-only identities, not shared production administrators. Prerequisites are Go, Docker, kubectl, Helm and a reachable local cluster. Build `build/platform.Dockerfile`, publish only to your approved local registry, and set `WORKER_IMAGE` to its cluster-reachable digest reference, not a mutable tag.

```sh
go build -o bin/infrakube-platform ./cmd/platform
go build -o bin/infractl ./cmd/infractl
python3 hack/platform-lab.py up --context k3d-mycluster --image="$WORKER_IMAGE"
kubectl --context k3d-mycluster -n infrakube-lab port-forward --address 127.0.0.1 service/postgres 15432:5432
kubectl --context k3d-mycluster -n infrakube-lab port-forward --address 127.0.0.1 service/identity 15556:8080
kubectl --context k3d-mycluster -n infrakube-lab port-forward --address 127.0.0.1 service/prometheus 15590:9090
python3 hack/platform-lab.py serve --context k3d-mycluster
```

Run each port-forward in its own terminal. Open `http://127.0.0.1:18080`. Alice is a Catalog-only operator, Bob is a separate approver explicitly scoped to both demo teams, Viewer is Catalog read-only, Admin manages both demo teams and Outsider has no team access. In this lab the issuer's `catalog-approvers` group deliberately maps to both namespaces; the group name itself never determines permissions. Search changes use Admin to request review and Bob to approve, never Admin to perform both actions. The source metric is explicitly synthetic: real Prometheus scrapes a deterministic local fixture; 91 percent is not measured Redis utilization. Both engines create real, authenticated, tiny Redis workloads in separate namespaces, not paid cloud instances.

The bootstrap packages the sample Helm chart, serves it read-only from the fixture, and pins that fixture to the selected worker image. It does not silently install or upgrade Argo CD CRDs in a shared cluster. For a fresh, administrator-approved Argo installation, use the following separate step; reuse an existing compatible Argo installation instead when appropriate.

```sh
helm upgrade --install infrakube-argocd argo-cd \
  --repo https://argoproj.github.io/argo-helm --version 10.20.4 \
  --kube-context k3d-mycluster --namespace infrakube-argocd \
  -f deploy/platform/argocd-values.yaml \
  --set-string "server.extraContainers[0].image=$WORKER_IMAGE" \
  --wait --timeout 180s
kubectl --context k3d-mycluster apply -f deploy/platform/argocd-health.yaml
kubectl --context k3d-mycluster apply -f deploy/platform/lab-application.yaml
kubectl --context k3d-mycluster -n infrakube-argocd port-forward --address 127.0.0.1 service/argocd-server 18443:443
```

The Argo UI is `https://127.0.0.1:18443` with a local certificate and the same OIDC identities; its built-in admin is disabled. Local manifests intentionally pin one lab node. Change the node selector consistently when using another cluster. Do not apply these fixed namespaces, identity issuer, destination permissions or development transports to production unchanged. Bump the Helm chart version when changing its contents so Argo does not reuse a cached package.

`python3 hack/platform-lab.py backup` exports metadata, encrypted artifacts and authenticated encrypted archives from each stack's state PVC outside the cluster. It fences new scheduler dispatch, refuses active/unresolved writers and uses temporary non-root read-only backup Jobs with scoped credentials. A checkpoint is complete only after its `complete.json` manifest with file hashes is written. Protect the artifact key separately. Production should use a separately recoverable remote backend, external metadata and immutable retention under explicit organizational ownership.

For a capacity-constrained Docker Desktop, the lab can instead use an already installed native PostgreSQL, bound only to `127.0.0.1:15432`. Start `python3 hack/platform-lab.py database` in a separate terminal, then use `python3 hack/platform-lab.py up --host-database --database-egress-cidr=DOCKER_HOST_GATEWAY_IP/32 --image=PINNED_WORKER_IMAGE`. Resolve `host.docker.internal` inside the Docker network to obtain that gateway address; never broaden this rule to a subnet. Workers authenticate through Docker Desktop's host gateway, and the original in-cluster database PVC is retained with its Deployment scaled to zero. This starts a separate empty lab database; it does not migrate or replace records in an existing database. Host database files remain in ignored `.local/platform/postgres`. No unrelated Docker caches or volumes need deletion.

`infrakube-platform backup-state --config=WORKER_CONFIG --stack=STACK_ID` runs with the stack's own PVC mounted at the configured data directory and its existing database/key environment. It obtains scheduler and state-execution guards and refuses active or unresolved writers before emitting an authenticated encrypted archive. The offline `--directory` form requires the operator to stop all writers first. Restore accepts only an empty offline destination and never overwrites active state. Coordinate metadata and state checkpoints while the platform is quiescent; independent exports are not an atomic cross-system backup.

## Validation

### Isolated release-readiness gate

See the [platform testing guide](platform-testing.md) for a framework overview, phase-by-phase explanation, scenario matrix, live logs and GitHub Actions evidence.

Run `python3 hack/platform-readiness.py --download-engines`. This requires Go with race-detector support, Python 3, Node, native PostgreSQL tools (`initdb`, `pg_ctl`, `psql`), and Playwright Chromium. The download flag opts into missing Terraform/OpenTofu downloads from pinned official releases with verified archive SHA-256 checksums; existing supported engine installations take precedence and their exact versions are recorded. To use the download pins on a workstation with other versions installed, pass explicit executable paths with `--terraform` and `--tofu`. Use `--postgres-bin /path/to/postgresql/bin` when PostgreSQL is not discoverable through `pg_config` or PATH. Browser setup, if missing, is `npm ci --prefix test/e2e/platform` followed by `cd test/e2e/platform && npx --no-install playwright install chromium`.

The runner creates its own SCRAM-authenticated, loopback-only PostgreSQL cluster and disposable schemas, signed OIDC test identities, real HTTP API, namespace-scoped non-owner worker roles and private native state. Both actual engines execute the built-in `terraform_data` module in `pkg/platform/testdata/local-data`, requiring no external providers, cloud accounts or paid resources. It clears inherited cloud/Kubernetes/engine credentials, does not read the lab credentials or existing database, and removes only its owned temporary workspace after stopping its PostgreSQL instance. Engine downloads and Go build/module caches can use the network; infrastructure scenarios themselves are local and free of cloud API calls.

| Coverage | Executed checks |
| --- | --- |
| Native lifecycle | Saved-plan create, update, no-op inventory/apply, read-only drift with and without changes, native state integrity and replay rejection on Terraform and OpenTofu. |
| Identity and roles | Real signature/issuer/audience/expiry validation, invalid/spoofed identities, viewer/operator/reviewer/scoped admin/global admin/module owner/editor boundaries, tenant isolation, pagination, worker RLS and settings write denial. |
| Review and policy | Independent review, scoped self-approval, admin self-approval, digest mismatch, concurrent approval conflicts, explicit denial, additive module/global safeguards, module/engine allowlists, required tags, change limits, delegated group boundaries and stale revision conflicts. |
| Destructive changes | Real native deletes and replacements denied by default, denied by module safeguards even when globally allowed, and executed only after both policies explicitly permit them. Stack deletion and destroy requests cannot bypass review. |
| Approval freshness | Global/module policy, module delegation, approver-role, source, secret-version and expiry changes block old approvals; an unrelated module's approval survives a module edit. |
| Integrity and recovery | Authenticated saved-plan tampering rejection, encrypted native-state backup/restore, corrupted/archive-overwrite rejection, invalid-input correction, and attested read-only recovery after native apply without replay. |
| Dashboard and API | Go unit/PostgreSQL integration tests with the race detector, Go vet, JavaScript syntax, actual Chromium navigation/form regressions, public secret projection checks and identity rate enforcement. |

Live phase/scenario progress appears in the terminal. The complete test start/result log persists at `.local/platform-readiness/readiness.log`; use `tail -f` to watch it or add `--verbose` to also print every Go test in the running terminal. JSON and JUnit results persist alongside it as `report.json` and `junit.xml`, or under `--output-dir`. These latest-run files contain tool versions, phase/test outcomes, durations and bounded, redacted failure diagnostics, not raw plans, state or credentials. The gate fails if either real engine subtree is missing, skipped or incomplete. Ordinary `go test` skips real-engine tests unless explicitly enabled; use the runner for release evidence. Test the runner itself with `python3 -m unittest discover -s hack -p test_platform_readiness.py`.

`.github/workflows/platform-readiness.yaml` runs the same gate on relevant pull requests and manual dispatch, using read-only repository permissions and uploading the progress log and two reports. Adding this workflow does not mean a remote CI run has occurred. The harness directly orchestrates synchronous local workers; it does not certify Kubernetes Job admission, network policies, interrupted remote writers, real enterprise IdP configuration, cloud IAM/providers, HA/failover or production load. Those remain explicit staging/release gates, not silently mocked passing claims.

### Live lab acceptance

Run `go test -race ./pkg/platform/... ./cmd/platform ./cmd/infractl` and `go vet ./pkg/platform/... ./cmd/platform ./cmd/infractl`. Set `INFRAKUBE_TEST_DATABASE_URL` to a disposable PostgreSQL database to include transactional saved-plan, immutable artifact, append-only audit and stale-approval tests. Those tests create and remove only randomly named test schemas.

With the lab and real identity provider running, run `node test/e2e/platform-browser.mjs`, then `python3 test/e2e/platform-lifecycle.py`. The lifecycle test deliberately mutates only labeled lab namespaces: independent digest-bound approval, actual OpenTofu provisioning and resize, Argo current-generation health and authenticated PostSync, actual Terraform provisioning in a second team, scoped access denial, read-only drift, metrics provenance and AI-off behavior. It toggles the Catalog cache size on each successful run. An earlier failed Argo synchronization may need an explicit normal resync after its infrastructure failure is safely recovered; never bypass health gates to continue the test.

The completed local acceptance produced `.local/platform/lifecycle-report.json`, `.local/platform/browser-acceptance.json`, `.local/platform/tui-acceptance.json` and nine screenshots. A real apply timeout was investigated without replaying its plan: terminal writer Jobs were removed, Pod-bound credentials revoked, and three orphaned Kubernetes resources were adopted into native state using a temporary read-only provider identity while scheduler/state guards were held. Resource identities and versions did not change; the authenticated recovery record then required a new plan and independent approval. This was an administrator-operated local recovery, not an automated generic adoption feature.

The live backup test exported metadata and two authenticated encrypted native-state archives outside Kubernetes. Verification restored metadata into a separate connection-restricted disposable database, decrypted and checked every saved-plan digest, confirmed restored audit immutability, and restored three resources from each native-state archive into empty private directories. The disposable database was dropped afterward. Reports and encrypted checkpoints remain under `.local/platform/`; retain the artifact key separately. Restoring files and records is proven here, not regional failover or continuing a cloud apply during cluster loss.

Repeat the non-destructive restore check with `python3 test/e2e/platform-restore.py .local/platform/BACKUP_DIRECTORY` after a successful `backup`. The harness currently targets the native host database lab mode. It verifies the complete manifest, restores native state only into temporary private directories, checks saved-plan authentication/digests through the real store implementation, tests restored audit immutability, drops its isolated database and removes plaintext state copies. It never rewrites live metadata or mounts a live state PVC writable.

At idle, the measured lab Pods used approximately 1 GiB combined, primarily the real OIDC server and Argo components; each actual Redis instance used approximately 3 MiB. Execution is capped at one concurrent worker. These measurements exclude the pre-existing cluster, unrelated applications and host processes. Docker Desktop storage remains constrained, including disk pressure on one pre-existing node; the lab is pinned to a pressure-free node. Do not prune unrelated images, caches or volumes to make room.

## Remaining production and expectations gates

This is a working local platform, not completion of every organizational requirement in `expectations.md`. The legacy controller's existing resources are not automatically migrated into the new Stack API.

| Area | Remaining work before an enterprise rollout |
| --- | --- |
| Cloud execution and adoption | Certify per-stack workload identities and native remote backends, implement reviewed no-churn Atlantis/state handover, and test recovery against the actual cloud APIs. The proven catalog currently contains only the namespace-local Redis simulation. |
| Enterprise identity | Configure the organization's real issuer, group claims, TLS and revocation policy; replace the lab API's borrowed kubeconfig with a restricted platform identity. Shared sessions and coordinated multi-replica API revocation are not implemented. |
| Delivery integrations | GitHub PR checks/comments, Kargo promotion, Backstage registration, platform-operational telemetry/log exports, alert delivery and shipped Datadog/Grafana dashboards are not implemented. Argo is real, but the lab deliberately uses a local Helm fixture instead of pushing Git changes. |
| Compliance and retention | Signed release artifacts, SBOM/scanning gates, approved registry mirrors, FIPS/GovCloud certification and externally immutable audit retention require their own implementation and validation. Database append-only controls do not replace external retention. |
| Operations | Validate capacity beyond the one-stack-per-namespace model, HA/upgrade behavior, remote disaster recovery, release/conversion procedures and an explicit on-call/maintenance ownership model. |
| External connectors | Bedrock, Vertex, Gemini, Anthropic, OpenAI-compatible and Datadog adapters have local protocol tests; real account permissions, model availability, billing controls and production endpoints still require account-specific acceptance. AI remains off in this lab. |
