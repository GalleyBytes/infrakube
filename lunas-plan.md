# Infrakube Product Completion Plan

This is an implementation handoff for turning Infrakube into a complete, self-hostable product that meets every requirement in `expectations.md` and adds the foundations needed to operate it safely. The product includes the Kubernetes execution agent, control plane, API, web dashboard, CLI, integrations, persistence, and operational packaging. This change only creates the plan; it does not implement any product behavior.

## 1. Product direction and recommended decisions

- Treat Infrakube as one product with one release and support story. The controller, API, UI, CLI, and optional multi-cluster services are first-party Infrakube components, not separate products users must assemble or depend on.
- Keep a complete single-cluster installation self-hostable and usable without a separate Stella service. Offer the same Infrakube control-plane services in a multi-cluster topology when needed; the control plane must be optional for local Kubernetes reconciliation, not a runtime dependency for a task already in progress.
- Retire or fold Stella only after inventorying its code, data, users, and useful capabilities. Reuse capabilities that meet Infrakube requirements, but do not preserve a separate product boundary or carry Stella-specific names and dependencies into the new design by default.
- Preserve Kubernetes `Terraform` and `Tofu` resources as the execution contract and source of desired stack configuration in GitOps-managed clusters. The control plane stores identity, users, audit records, run events, policies, and durable artifacts; it must not create a second, conflicting desired-state reconciler. API and UI edits in GitOps-managed installations should create or update Git changes, while direct-management installations may write resources through the authorized agent.
- Recommended service boundaries: retain the existing Go `controller-runtime` agent; add a Go control-plane API with a versioned REST/OpenAPI contract for users and clients; use versioned gRPC for agent communication if the existing protocol proves suitable; build the web application against the same REST API; and ship a Go `infrakube` CLI using that API.
- Recommended persistence baseline: PostgreSQL-compatible durable metadata storage plus an S3-compatible artifact store for plans and logs. Support external production services and provide a non-production local profile; never make audit or artifact retention depend solely on Kubernetes objects, pod logs, or ephemeral volumes.
- Keep Terraform and OpenTofu support explicit and test their shared behavior in parity. Record a licensing and binary-distribution decision before claiming versions are supported; do not silently prefer one tool or download unverified binaries.
- Treat the requirements as production acceptance criteria, not a promise that every external integration must be enabled in every installation. Integrations may be optional, but the product must ship the interfaces, secure defaults, tested reference configuration, and documentation needed to use each one.

## 2. Repository baseline and implementation constraints

- The current repository is a Go Kubernetes operator with `Terraform` and `Tofu` CRDs under `pkg/apis/infrakube/v1`, generated CRDs under `deploy/crds`, typed clients under `pkg/client`, and separate reconcilers in `pkg/controllers/tf_controller.go` and `pkg/controllers/tofu_controller.go`.
- Task pods run the task image and use a per-resource PVC. `pkg/controllers/scripts/tf.sh` and `pkg/controllers/scripts/tofu.sh` write a local `tfplan` during plan and apply that path later. `requireApproval` currently injects an approval sidecar; the API comments describe a file-based approval signal on the PVC.
- The task entrypoint in `task-container-build-tools/scripts/entrypoint/src/main.rs` streams raw task output to stdout and a file. The scripts can write module outputs into a Kubernetes Secret, and the Terraform CRD can optionally copy outputs into status. Plan, log, status, and output handling therefore need explicit confidentiality controls.
- The current manifests are raw YAML under `deploy/`; `deploy/deployment.yaml` has one replica, while leader election is configurable but disabled by default in `cmd/manager/main.go`. `deploy/clusterrole.yaml` and the generated per-task Role contain broad permissions that need a least-privilege review. The manager metrics address is declared but its metrics listener is commented out.
- `README.md` documents the operator and quick start; there is no control-plane API server, web dashboard, product CLI, Helm chart, durable audit store, or published migration process in the current repository.
- The working tree already contains user changes to `cmd/manager/main.go`, both controller files, and new files under `pkg/controlplane/` and `pkg/controllers/managed_events.go`, in addition to the untracked `expectations.md`. Preserve these changes. Before building on them, review them as in-progress work, especially the Stella-specific flags and labels, shared-secret transport, desired-resource synchronization/pruning, and best-effort event publishing. Do not assume they are accepted architecture or remove them without permission.
- Keep changes incremental and testable. Do not replace the two reconcilers wholesale before behavior is captured in tests. Do not deploy to a user's cluster as part of implementation; use unit tests, envtest, local kind, and CI fixtures.

## 3. Ordered implementation sequence

### Phase 0: Establish scope, preserve current work, and decide architecture

#### 0.1 Capture a safe baseline

- How: Record the starting branch, worktree state, existing generated files, current test results, and image/build commands. Protect all pre-existing worktree changes and create the plan or implementation branches without overwriting user work.
- How: Read `expectations.md`, `README.md`, `DEVELOPMENT.md`, `Makefile`, CI workflows, CRD types, controllers, runner scripts, task image, and deploy manifests. Confirm what is implemented, what is only a field/comment, and what is missing.
- Deliverable: A requirement-to-code inventory with links to relevant files, known behavior, tests, and an explicit "not implemented" list for the API, UI, CLI, audit store, chart, and external integrations.
- Gate: No feature is called "existing" merely because a CRD field exists; its behavior must be demonstrated by a test or a manual acceptance fixture.

#### 0.2 Inventory the predecessor and Stella

- How: Inspect the accessible `terraform-operator` and Stella source, deployment, data model, API, dashboard, auth, and migration materials. Build a table of capabilities that should be reused, redesigned, deprecated, or intentionally omitted.
- How: Identify any existing customers, CRD manifests, state/backend conventions, API consumers, user accounts, secrets, audit records, and integrations that could be disrupted. Do not infer that a code repository is safe to archive merely because Infrakube is intended to replace it.
- Deliverable: A migration and retirement inventory with source references, user-impact notes, compatibility obligations, and a proposed sequence for freezing, migrating, deprecating, and archiving Stella or predecessor components.
- Gate: No Stella service, database, or API becomes a required dependency of Infrakube. Any capability reused from Stella has an Infrakube-owned interface, tests, and operational documentation.

#### 0.3 Write architecture decision records before implementation

- How: Record decisions for single-cluster and multi-cluster deployment modes, desired-state ownership, API ownership, agent transport, database and object storage, authentication, team/namespace mapping, Terraform versus OpenTofu distribution, retention, upgrade compatibility, and ownership/on-call.
- Recommended default: Kubernetes resource specs remain authoritative for GitOps-managed stacks; the Infrakube API is authoritative for users, policies, events, artifacts, and approval decisions; UI and CLI actions are explicit and auditable; the local operator can continue safe reconciliation when the central service is unavailable.
- Recommended default: Use short-lived, cluster-scoped workload identity or mTLS for agent connections with certificate/token rotation and server certificate verification. Do not use a shared long-lived bearer secret or a flag that disables TLS verification as the production authentication model.
- Recommended default: Use PostgreSQL-compatible metadata storage and S3-compatible encrypted object storage, with durable external services for production and a clearly marked development profile for local testing.
- Recommended default: GitOps mode never has a dashboard or central service silently overwrite the Git source of truth. Direct-management mode may create and update CRs through an authenticated, authorized API path.
- Deliverable: Short ADRs with tradeoffs, failure behavior, upgrade implications, and acceptance tests. If an owner decision is unavailable, proceed using the recommended defaults in this plan and leave a clearly scoped follow-up, not a hidden architectural fork.

#### 0.4 Define product and operational ownership

- How: Decide the supported user personas, initial enterprise deployment shape, Entra tenant/group claims, mapping of PD teams to Infrakube teams and Kubernetes namespaces, audit retention target, RPO/RTO, cloud providers, GovCloud endpoints, supported Kargo/GitHub/Argo/Backstage versions, and who owns on-call and security response.
- How: Decide whether to support a vendor-style SLA or document the project as software operated by the adopter. Do not imply SOC 2, FedRAMP authorization, 24/7 response, or a CVE SLA until the required organization and evidence exist.
- Deliverable: A product charter and support matrix that make the meaning of "all inclusive" concrete: all core components ship together, and every item in `expectations.md` has an owner, acceptance test, release tier, and documented dependency.

### Phase 1: Define shared contracts and make the execution model explicit

#### 1.1 Create a stable stack, run, task, and approval model

- How: Define stable identifiers for organization/team, cluster, namespace, stack, desired generation, run, task attempt, backend/workspace identity, source commit, plan artifact, policy evaluation, and approval decision. Keep Terraform and Tofu identifiers unambiguous.
- How: Define lifecycle conditions such as `Accepted`, `Progressing`, `AwaitingApproval`, `Ready`, `Failed`, `Drifted`, `Deleting`, and `Suspended`, including observed generation, timestamps, reason, and safe user-facing message. Do not treat ephemeral Pod phase as the product-level run history.
- How: Define event ordering, idempotency keys, correlation IDs, version compatibility, and ownership of each field between CR status, agent state, API database, and object storage.
- Deliverable: Versioned Go domain types and API schemas, documented state-transition diagram, and contract tests shared by the controller, service, CLI, UI API client, and integrations.

#### 1.2 Version and validate Kubernetes APIs

- How: Extend `pkg/apis/infrakube/v1` through Kubernetes validation/defaulting conventions, regenerate deepcopy/OpenAPI/client/CRD outputs through the repository's `Makefile` targets, and ensure generated artifacts remain checked in consistently.
- How: Add status conditions and fields only when they convey stable user-visible state. Keep secrets and full sensitive outputs out of spec and status. Add schema validation for mutually exclusive and required settings, tool versions, module sources, and deletion/approval policy.
- How: Keep Terraform and Tofu schemas behaviorally aligned where semantics match. Document intentional engine differences rather than maintaining accidental differences between `tf_types.go` and `tofu_types.go`.
- Deliverable: CRD schema tests that assert defaults, validation, status subresource behavior, and serialization. Document which fields are stable API and which require deprecation before removal.

#### 1.3 Establish a shared execution contract without a risky rewrite

- How: Capture current Terraform and Tofu behavior with tests before extracting common lifecycle code. Define a shared runner interface for init, plan, show, apply-exact-plan, destroy-plan, outputs, and version/lock-file reporting.
- How: Keep engine-specific commands and compatibility behavior behind explicit Terraform and OpenTofu adapters. Reuse common controller workflow transitions, run IDs, artifact handling, audit events, locks, and policy gates where their semantics are identical.
- Deliverable: Parity tests exercise the same workflow scenarios against both adapters, including failure, retry, approval, destroy, and sensitive output cases. Refactoring is accepted only if it preserves existing supported behavior or explicitly documents a breaking migration.

#### 1.4 Add test seams for the new product components

- How: Create interfaces and test fixtures for the metadata store, artifact store, identity provider, agent transport, policy evaluator, notification sink, and clock. Keep test doubles deterministic and make errors observable.
- How: Extend the existing Go unit and envtest suites; add API contract tests and independent UI/CLI test runners only after their stacks are selected. Add a local development profile with synthetic identity and non-production storage.
- Deliverable: A CI path that can prove the product's core behavior without paid cloud access or a user's live Kubernetes cluster.

### Phase 2: Make plan, approval, apply, locking, and deletion safe

#### 2.1 Implement immutable plan artifact handling

- How: Replace reliance on a filename such as `tfplan` on a shared PVC with a first-class artifact record and encrypted durable object. Record a cryptographic digest, tool and version, stack identity, generation, source revision, workspace/backend identity fingerprint, lock-file digest, creation time, and policy evaluation version; never include credential values in metadata.
- How: Upload atomically and verify the digest after every store, retrieval, transfer, and before execution. Bind the artifact to the exact resource generation and execution identity; reject missing, expired, mismatched, or tampered plan files instead of silently regenerating or applying them.
- How: Retain the local PVC only as runner working space or a cache. Plan retention, access control, encryption, and expiry must be controlled independently of pod cleanup, PVC deletion, and `keepCompletedPods`.
- Deliverable: A plan artifact is retrievable after the task pod and controller are deleted, and the UI/API can reference it without exposing its raw contents or credentials.

#### 2.2 Replace sidecar-only approval with a first-class audited decision

- How: Make plan completion create an `AwaitingApproval` state tied to the exact plan digest. Implement approve and deny actions through the authenticated API, dashboard, and CLI; record actor identity, decision, timestamp, reason, request ID, and plan digest in the durable audit store.
- How: After approval, the agent must fetch and verify the same immutable plan and execute `terraform apply <approved-plan>` or the OpenTofu equivalent. It must not issue another plan. A changed spec, commit, tool version, lock file, workspace, policy result, or plan digest invalidates the approval and requires a new plan and decision.
- How: Require explicit approval for destroy plans. Support optional separation of duties and organization policy for two-person approval. Keep the existing sidecar only as a time-bounded compatibility path if it can produce the same authenticated and durable approval record; otherwise deprecate it with a documented migration.
- Deliverable: Tests prove that the exact approved bytes are applied, altered/missing plans cannot apply, approval for an old generation cannot approve a new one, denied plans never apply, and every decision has an immutable audit record.

#### 2.3 Enforce one active run per Terraform state

- How: Normalize a backend/workspace identity without persisting backend credentials. Acquire a distributed Infrakube lock before scheduling a state-mutating run and also honor the backend's native lock, including S3 and DynamoDB locking.
- How: Prevent two resources, clusters, or API requests from starting concurrent work against the same state. Make lock ownership, lease expiry, heartbeat, takeover rules, and manual break-lock behavior explicit and durable; do not rely on an in-memory cache as the cross-replica lock.
- How: Make `unlock` a permissioned, reason-required, audited operation with a confirmation showing the affected cluster, stack, backend identity fingerprint, and current holder. Never delete or bypass a remote backend lock automatically to clear an Infrakube queue.
- Deliverable: Concurrency tests cover duplicate requests, multiple controller replicas, multiple resources targeting one state, expired leases, backend lock contention, and explicit lock break.

#### 2.4 Bound retries and recover safely from interrupted runs

- How: Classify failures as retryable, terminal, or requiring operator intervention. Apply bounded attempts, exponential backoff with jitter, deadlines, and rate limits; record attempt count and next retry time in durable state.
- How: Make task creation and event processing idempotent. Persist enough run and artifact metadata to reconstruct task state after a controller restart or cluster upgrade.
- How: Treat interruption during apply as an uncertain state, not an ordinary failure. Inspect the backend lock and state, preserve evidence and logs, and require explicit safe recovery when the apply outcome cannot be proven. Do not hot-loop or automatically rerun apply against an uncertain state.
- Deliverable: Failure-injection tests kill the controller and task pods at init, plan, approval, apply, and output steps and verify no duplicate unsafe apply, lost approval, unbounded retry, or orphaned lock occurs.

#### 2.5 Make destructive deletion opt-in

- How: Change the default deletion behavior so deleting a CR does not destroy infrastructure. Prefer an explicit, clearly named destroy-on-delete opt-in with validation and an approval requirement; if `ignoreDelete` remains for compatibility, define its default and semantics without relying on an ambiguous zero-value boolean.
- How: Provide a staged migration for existing resources whose current deletion behavior may differ. Never silently change active resources to destroy or silently skip a previously expected destroy without a migration notice and observable condition.
- How: Ensure deletion plans pass policy and approval gates and use the exact approved plan. Define finalizer behavior for protected, pending, failed, and explicitly destroy-enabled resources.
- Deliverable: Unit and envtest cases prove a default CR deletion cannot invoke destroy, explicit destroy does, approval is required, and finalizers remain understandable when an operation is blocked.

#### 2.6 Protect outputs and run results

- How: Keep output publishing opt-in and separate secret outputs from non-sensitive data. Propagate Terraform/OpenTofu sensitivity metadata; sensitive values may go only to a Kubernetes Secret or an explicitly configured secure external store, never CR status, API list responses, logs, metrics, or notifications.
- How: Preserve output include/omit filters, validate key names and target ownership, and scope generated Secrets or ConfigMaps to the owning namespace and stack. Sensitive values go only to Secrets or an approved secure external store; a ConfigMap may contain only values verified as non-sensitive. Do not let a stack write into another team's Secret or ConfigMap.
- How: Make status output opt-in for non-sensitive values only, with a safe default of off. Make API/UI responses apply server-side field-level authorization and redact before persistence or presentation.
- Deliverable: Tests cover Secret and ConfigMap output delivery and inject unique secret markers into variables, outputs, errors, plans, and task logs, then assert the markers do not appear in status, API viewer responses, event messages, logs, or metrics.

### Phase 3: Enforce security, isolation, and supply-chain policy

#### 3.1 Implement identity, authentication, and authorization

- How: Add Entra OIDC login for users, validate issuer, audience, signature, nonce, expiry, and group claims, and map approved PD groups to Infrakube teams and roles. Do not use shared administrator accounts.
- How: Define roles for viewer, operator, approver, policy administrator, and platform administrator, with least privilege for each operation. Enforce organization/team/cluster/namespace/stack scope on every API read and write, not only in the UI.
- How: Use short-lived user and agent credentials, safe session/cookie settings, CSRF defenses for browser actions, credential rotation, and a logged break-glass process. Never put long-lived bearer secrets in CRs, configmaps, URLs, task logs, or source control.
- Deliverable: Identity and authorization tests cover valid and invalid Entra claims, group-to-team mapping, role boundaries, expired/revoked sessions, cross-team reads, cross-team mutations, and break-glass audit.

#### 3.2 Enforce tenant and namespace isolation

- How: Add validating admission policy through a webhook or a supported Kyverno policy bundle. Bind each namespace to an owning team and approved cluster identity.
- How: Reject cross-namespace secret references, unapproved service accounts, backend/workspace identities outside the team's policy, broad shared IAM roles, unapproved output targets, and resource impersonation through labels or annotations.
- How: Require per-stack cloud identity, with one least-privilege IRSA role per stack where AWS is used. Prefer generated or explicitly selected per-stack service accounts with constrained annotations; prevent the operator's own credentials from being inherited by task pods.
- How: Revisit the broad rules in `deploy/clusterrole.yaml` and the generated Role in `pkg/controllers/tf_controller.go`. Grant only required verbs/resources; restrict resource names where Kubernetes supports it; make Kubernetes-backend Secret and Lease access specific to the stack. Ensure Terraform and Tofu receive equivalent restrictions.
- Deliverable: Admission and RBAC tests prove team A cannot read or use team B's backend, Secret, IAM role, outputs, plan artifact, or run actions. Include a negative test for a namespace deliberately attempting each bypass.

#### 3.3 Secure secrets and task execution

- How: Make secret values reference-only in stack specs, sourced from Kubernetes Secrets provisioned by External Secrets or from approved Secrets Manager integrations. Add migration warnings and a safe transition for any existing inline credential configurations.
- How: Redact secrets before task output reaches stdout, files, API, UI, audit events, or notifications. Do not assume Terraform's human-readable plan output always redacts arbitrary values. Use a typed JSON plan viewer that respects sensitivity metadata and fails closed if redaction cannot be proven.
- How: Harden task pods with non-root execution, dropped capabilities, seccomp, read-only filesystem where compatible with mounted workspaces, restrictive service accounts and token mounts, resource limits, deadlines, and no privileged host access. Restrict network egress to configured source, provider, backend, and identity endpoints.
- How: Audit plugins, sidecars, downloaded execution scripts, and custom images as part of the task trust boundary. Disable arbitrary downloads by default and require approved sources and integrity verification.
- Deliverable: Security tests validate pod security settings, secret redaction across all sinks, denied untrusted egress in the supported policy setup, and safe failure when redaction or secret resolution fails.

#### 3.4 Enforce module, provider, lock-file, and policy controls

- How: Parse module sources and enforce an allowlist for approved git hosts, registries, protocols, and refs. Do not rely on substring matching for URL policy; cover go-getter URL variants and redirects.
- How: Configure provider registry allowlists/mirrors and enforce `.terraform.lock.hcl` or the OpenTofu equivalent on every run. Fail closed if the lock file is absent or does not match the approved provider checksums; never run implicit provider upgrades in production.
- How: Generate a machine-readable plan, evaluate OPA or Conftest policy before any apply, store the policy bundle/version and decision with the run, and block apply on failure or evaluator error. Display policy findings without leaking sensitive plan values.
- Deliverable: Tests cover malicious/unapproved sources, provider mirror enforcement, missing or tampered lock files, policy pass/fail/error, and a guarantee that no apply starts after a blocked policy result.

#### 3.5 Build a verifiable supply chain and GovCloud mode

- How: Pin all production images by digest and pin tool downloads with signed/checksummed metadata. Default to known release images and disable runtime internet download unless an explicit approved mirror configuration is present.
- How: Add multi-architecture SBOM generation, image signing, build provenance, vulnerability scanning with Trivy and Wiz where available, and release gates to `.github/workflows/`; document the verification command operators use before install.
- How: Define an enforceable CVE triage/remediation target and a published security disclosure process in `SECURITY.md`; assign owners before claiming a remediation SLA.
- How: Add a GovCloud deployment profile with FIPS-compatible endpoints and cryptography, approved egress only, mirrored images/providers/modules in ECR or other approved registries, and no dependency on outbound public endpoints during execution.
- Deliverable: CI verifies signatures, provenance, image digests, SBOM presence, and scan policy. A GovCloud-like network test proves the profile runs with only documented endpoints.

### Phase 4: Build the Infrakube control plane, API, durable history, and audit

#### 4.1 Implement the first-party control-plane service

- How: Add a versioned Go service for organization/team/cluster registration, stack inventory, run history, approval requests, audit queries, policy configuration, and user-facing operations. Keep Terraform execution in the cluster agent.
- How: Add a versioned REST/OpenAPI contract for the dashboard and CLI, with authentication, authorization, input validation, pagination, stable error codes, request IDs, idempotency keys for mutations, and audit hooks.
- How: Add versioned outbound agent communication for registration, heartbeats, resource/task events, approval state, and desired management operations. Review the existing `pkg/controlplane/proto/v1alpha1` before reuse; add protocol version negotiation, per-cluster identity, replay protection, cursors, bounded payloads, and reconnect semantics.
- How: Do not prune or delete Kubernetes resources merely because an agent disconnects, a list call fails, a lease expires, or a desired-resource response is empty. Define a separate authenticated decommission action with explicit scope and audit.
- Deliverable: API and protocol contract tests prove backwards compatibility, authentication, idempotent retries, duplicate/out-of-order event handling, reconnect replay, and local reconciliation during control-plane downtime.

#### 4.2 Persist events and approvals reliably

- How: Store append-only run/task/approval events in durable metadata storage with stable event IDs and server-side timestamps. Use an agent outbox or equivalent durable queue so a network outage does not silently lose audit events.
- How: Make consumers idempotent and preserve event ordering per stack. Bound offline queue growth, surface backpressure, and document what happens if the local disk is exhausted or the central service is unavailable.
- How: Record the authenticated human actor, approval/denial reason, exact plan digest, source commit, tool version, policy decision, cluster, stack, and time for each approval and apply. Store a tamper-evident audit chain or equivalent append-only control, and enforce retention outside the cluster.
- Deliverable: Audit tests prove ordinary API users cannot alter or delete records, retries do not duplicate events, server data survives pod/cluster restart, and approved retention/backup restoration can be demonstrated.

#### 4.3 Store plans, logs, and audit artifacts durably

- How: Define an artifact catalog with ownership, type, run ID, digest, encryption key reference, creation time, retention class, and access policy. Store objects outside task Pods and independently of PVC cleanup.
- How: Encrypt artifacts at rest and in transit, authorize every download server-side, use short-lived scoped download URLs if needed, and prevent cross-tenant access. Keep raw plan files restricted to execution and approved reviewers; expose only redacted structured diffs by default.
- How: Store logs as structured streams with stack/team/cluster/commit/run/task metadata, redact before ingestion, and apply retention and legal-hold behavior appropriate to the audit policy.
- Deliverable: Restart, Pod deletion, PVC loss, and cluster replacement do not erase retained audit data, plan history, or logs. Unauthorized users cannot fetch artifacts by guessing IDs or URLs.

#### 4.4 Provide API, agent, and data-store operations

- How: Add health/readiness endpoints that distinguish process health, database readiness, object-store availability, and agent connectivity. Keep dependency failures visible and avoid falsely reporting a fully healthy service.
- How: Add schema migrations with forward/rollback rules, backup/restore procedures, retention jobs, encryption-key rotation, database connection limits, and object-store lifecycle policies.
- How: Set timeouts, rate limits, payload limits, pagination bounds, and queue caps. Treat control-plane loss as non-fatal to already-running local workflows, but do not allow unrecorded new human approvals or unsafe privileged actions.
- Deliverable: Integration tests cover dependency outages and recovery; operations documentation includes backup restore and key rotation exercises.

### Phase 5: Ship the dashboard, CLI, metrics, and user-facing workflow

#### 5.1 Build the web dashboard against the public API

- How: Add a browser application that uses only the authenticated Infrakube API, never a Kubernetes admin credential or direct browser-to-cluster request.
- How: Implement stack inventory and filters; cluster and controller health; run history and task timeline; status, drift, source commit and policy results; redacted plan diff; streamed structured logs; approval/deny with reason; and links to immutable audit history.
- How: Enforce role permissions in the API and reflect them in the UI. Separate read-only access from approve, deny, unlock, rerun, and admin actions. Provide accessible empty, loading, stale, permission-denied, and service-unavailable states.
- How: Make plan diff rendering data-driven and redacted. Never render raw secrets, complete outputs, or arbitrary HTML from plans/logs.
- Deliverable: Browser tests cover a read-only user, operator, approver, cross-team access denial, approval of an exact plan, rejected stale approval, log redaction, and service outage states.

#### 5.2 Build a scriptable CLI

- How: Add `infrakube` commands for listing stacks/runs, requesting or viewing plans, approving/denying, fetching logs, unlocking, and rerunning. Use the same API authorization and audit path as the dashboard.
- How: Add stable `--output json` formats and exit codes for automation; keep human output readable; support pagination and streaming without buffering unbounded logs.
- How: Never print tokens or secret output by default. Require confirmation for destructive actions and display stack, cluster, state fingerprint, plan digest, and consequences before confirmation.
- Deliverable: CLI tests verify every command against the API contract, JSON output stability, auth errors, unauthorized operation rejection, safe destructive confirmations, and nonzero exit codes on failed actions.

#### 5.3 Expose Prometheus metrics and monitoring assets

- How: Wire the existing metrics bind address into the controller manager and add API/control-plane metrics. Use bounded-cardinality labels; never use resource names, usernames, raw backend names, or secrets as metric labels.
- How: Measure run duration, run failures, drift count, queue depth, approval wait time, retries, lock contention, artifact upload failures, API latency, and agent health.
- How: Ship tested Prometheus/Grafana dashboards and alerts, Datadog dashboard/monitor definitions, and structured logs consumable by Loki and Datadog. Include stack/team/cluster/commit labels in logs only after authorization and cardinality review.
- Deliverable: Metrics tests verify names and values for success/failure paths and prove secret values do not appear in labels. Dashboard JSON and monitor definitions pass validation and include setup instructions.

### Phase 6: Add drift detection, integrations, and scale/recovery operations

#### 6.1 Implement scheduled drift detection

- How: Add per-stack schedules with jitter, bounded concurrency, quiet hours if needed, and configurable timeout. Use the same backend lock, source restrictions, lock-file rules, secret handling, and policy evaluation as normal plans.
- How: Use plan exit codes and structured plan data to distinguish clean, drifted, and failed checks. Persist a redacted diff and audit event, notify configured recipients, and expose drift status to API/UI/metrics.
- How: Never auto-apply drift by default. If explicit per-stack opt-in is added, require policy approval, documented safeguards, an auditable configuration change, and an unambiguous rollback/recovery path.
- Deliverable: Scheduler tests cover missed schedules, duplicate workers, overlapping runs, backend lock contention, drift/no-drift, failed checks, and opt-in behavior.

#### 6.2 Complete Argo CD and Kargo integration

- How: Publish tested Argo CD custom health checks for progressing, healthy, degraded, awaiting approval, and drifted states. Document sync waves and ignore rules for controller-owned status so Argo does not fight the operator.
- How: Define a Kargo promotion contract for module refs across staging, production, and GovCloud. Promotion must identify the exact source ref and environment, wait for the corresponding apply result, and block on failure, stale results, or policy rejection.
- Deliverable: GitOps fixtures demonstrate Argo status behavior and Kargo promotion stops until the expected verified apply completes.

#### 6.3 Complete GitHub and Renovate integration

- How: Use a least-privilege GitHub App or equivalent integration, verify webhook signatures, deduplicate deliveries, map PR commits to exact stack generations, and post required-check statuses.
- How: Post a concise redacted plan summary and durable authenticated link to the PR; do not post raw plan files, outputs, credentials, or unrestricted logs. Set status success only when the exact expected plan/apply workflow has satisfied its policy and approval requirements.
- How: Add Renovate configuration and examples for `terraformVersion`, module refs, task/controller images, and immutable image digests. Preserve lock-file updates and source allowlists.
- Deliverable: Contract tests verify webhook authentication, replay rejection, status lifecycle, stale-commit handling, comment redaction, and Renovate updates that preserve required pins.

#### 6.4 Complete Backstage and alerting integrations

- How: Ship a `catalog-info` example and document a Backstage link or plugin surface that points to the authenticated stack page and current run status without exposing privileged data.
- How: Alert on failed applies, prolonged drift, stuck approvals, lock contention, agent disconnects, artifact/audit storage failure, and controller crash loops. Make alert routing and ownership explicit.
- Deliverable: Examples and synthetic tests show correct component-to-stack linking and alert creation/resolution for each required failure and drift condition.

#### 6.5 Deliver controller and control-plane HA and disaster recovery

- How: Enable leader election by default for multi-replica controllers, verify work distribution and graceful handoff, set resource requests/limits, readiness/liveness/startup probes, termination grace periods, PDBs, and safe rolling upgrades.
- How: Make run locks and queues durable across replicas and clusters. Size workers, PVCs, artifact retention, API/database capacity, and storage cleanup against a documented target stack count and run concurrency.
- How: Document and test a disaster-recovery path when the cluster hosting Infrakube is unavailable. It must cover state/backend safety, recovery credentials, binary/version pinning, acquiring/releasing backend locks, an independent way to inspect recent audit/run evidence, and a two-person process for emergency manual Terraform/OpenTofu operations.
- How: Add runbooks for stuck runs, held locks, failed approvals, artifact-store outages, database restoration, controller crash loops, expired agent credentials, and capacity exhaustion, each with a named operational owner.
- Deliverable: Failure-injection and restore exercises prove replica handoff, cluster upgrade tolerance, recoverable audit data, bounded resource usage, and a safe recovery path without requiring the failed controller cluster.

### Phase 7: Package, version, and operate the complete product

#### 7.1 Ship installation and upgrade packaging

- How: Add a Helm chart for the controller/agent, API, dashboard, service accounts, RBAC, network policies, metrics, and optional central services. Keep CRD lifecycle and conversion-webhook ordering explicit; do not let an ordinary chart rollback silently downgrade a stored CRD schema.
- How: Keep raw `deploy/` manifests generated or reconciled from the same supported defaults. Provide single-cluster and multi-cluster values examples, external PostgreSQL/object-store configuration, local development profile, image digest pinning, ingress/TLS, OIDC, and secret-manager examples.
- How: Add supported Kubernetes versions, resource sizing, storage/backup prerequisites, upgrade/rollback matrix, and air-gapped/GovCloud installation guide.
- Deliverable: CI installs and upgrades the chart in a fresh local kind cluster, validates rendered manifests, verifies CRDs and webhooks, and exercises a Terraform and OpenTofu smoke workflow without contacting a user cluster.

#### 7.2 Version APIs and releases with a safe upgrade path

- How: Establish semver, changelog, immutable release artifacts, supported API versions, and a release checklist. Add conversion webhooks when introducing incompatible CRD versions and test conversion in both directions where supported.
- How: Provide upgrade notes and tooling for CRD storage-version migration, control-plane database migration, artifact schema compatibility, agent protocol compatibility, and rollback boundaries.
- How: Update controller and task image workflows to publish signed, multi-architecture, digest-addressable images and SBOM/provenance. Never make `latest` the production default.
- Deliverable: A tested N-to-N+1 upgrade and rollback matrix preserves stack specs, audit history, running work, and access controls.

#### 7.3 Resolve maintainer, licensing, and security ownership

- How: Publish a supported Terraform/OpenTofu version matrix and a documented licensing decision, including task image distribution and customer choice of executable.
- How: Define a second-maintainer or adopter-owned fork/maintenance decision, review policy, security contact, vulnerability disclosure instructions, CVE response ownership, and maintenance windows.
- How: Keep support commitments honest for a pre-release open-source project. Document which controls are product features and which require adopter-operated infrastructure or external certification.
- Deliverable: A release cannot claim production readiness until maintainers, security contact, upgrade owner, and runbook/on-call ownership are named.

### Phase 8: Provide an Atlantis and predecessor migration path

#### 8.1 Migrate Terraform resources without state churn

- How: Build a read-only preflight tool that maps Atlantis configuration, repositories, module refs, workspace/backend, variables, provider lock files, identity, and approval policy to Infrakube resources.
- How: Do not import or rewrite remote state unless the backend demands it. Before cutover, run plan-only validation and verify state lineage, serial, workspace, provider versions, lock behavior, and expected no-op plan.
- How: Support side-by-side operation per stack only with an ownership guard and verified backend lock semantics; prevent both Atlantis and Infrakube from applying the same state concurrently.
- How: Provide a staged cutover and rollback procedure that transfers apply ownership explicitly, retains audit evidence, and never requires a destroy/recreate or unreviewed apply.
- Deliverable: A migration fixture proves state remains unchanged, the first Infrakube plan is expected/no-op, duplicate writers are blocked, and rollback returns ownership safely.

#### 8.2 Fold or retire predecessor and Stella capabilities

- How: Map each useful predecessor API/dashboard feature to the Infrakube API, UI, CLI, or integration task. Preserve user-facing behavior only when it fits the new product contracts and security model.
- How: For Stella, export or migrate any required cluster registrations, users, desired resources, and event history; validate ownership and audit integrity before cutover. Remove Stella as a runtime dependency only after replacement behavior is tested.
- How: Provide deprecation dates, compatibility period, migration instructions, and an archive checklist. Do not delete repositories, databases, user data, or domains without explicit owner approval.
- Deliverable: New Infrakube installations and workflows operate without Stella. Existing useful data and integrations have a tested migration or documented intentional retirement.

### Phase 9: Prove end-to-end readiness and release in controlled stages

#### 9.1 Expand the automated test pyramid

- How: Keep `make test-unit`, `make test-integration`, and `make test-e2e` as the baseline. Add targeted Go tests for run transitions, retries, exact-plan integrity, status conditions, RBAC, admission, and serialization.
- How: Add API/database/object-store integration tests, agent protocol contract tests, OIDC/authorization tests, dashboard browser tests, CLI contract tests, and signed-image/release checks. Use fake cloud services for the default CI path and separate manually triggered cloud/GovCloud smoke tests.
- How: Add end-to-end fixtures for Terraform and OpenTofu covering clean plan, approved apply, denied apply, destroy approval, drift, policy failure, sensitive values, output publishing, artifact retention, audit lookup, lock conflict, agent outage, controller restart, and upgrades.
- How: Use static analysis and security tests for dependency vulnerabilities, container/image configuration, Terraform source restrictions, secret leaks, authorization boundaries, and webhook validation. Ensure failure diagnostics never include a secret.
- Deliverable: CI provides reproducible, non-paid proof of the complete core product. Optional infrastructure tests are separately scoped and cannot block ordinary local development on inaccessible cloud accounts.

#### 9.2 Run production-readiness acceptance reviews

- How: Walk every item in `expectations.md` with the product owner, security owner, and operator. For each item, attach a test, runbook, configuration example, or explicit accepted risk; do not close an item based only on code presence.
- How: Exercise backup restore, audit retention, exact-plan approval, secret-redaction checks, lock recovery, cluster outage recovery, Entra role mapping, signed image verification, chart upgrade, and migration in a production-like environment.
- How: Review the threat model and architecture decisions after testing; document residual risks and operator responsibilities. Gate release on critical security and correctness items, not dashboard polish.
- Deliverable: A versioned readiness report, supported deployment profile, documented residual risks, and a go/no-go decision from the named product/security/operations owners.

## 4. Requirement coverage map

- Security and compliance: Entra SSO/team RBAC is Phase 3.1; per-stack IRSA and tenant isolation are Phase 3.2; secret references and redaction are Phases 2.6 and 3.3; admission policy is Phase 3.2; signed images, SBOM, scans, CVE response, and disclosure are Phase 3.5; GovCloud/FIPS/approved endpoints are Phase 3.5; module/provider allowlists and lock files are Phase 3.4; OPA/Conftest plan gates are Phase 3.4.
- Robustness and correctness: exact-plan approval is Phase 2.1-2.2; state concurrency and S3/DynamoDB locks are Phase 2.3; scheduled drift is Phase 6.1; crash recovery and bounded retry are Phase 2.4; safe deletion is Phase 2.5; HA and cluster-upgrade tolerance are Phase 6.5; cluster-outage recovery is Phase 6.5.
- GitOps and integrations: Argo CD and Kargo are Phase 6.2; GitHub PR/check integration is Phase 6.3; Secrets/ConfigMaps outputs are Phase 2.6; Renovate is Phase 6.3; Backstage is Phase 6.4; failed-apply and prolonged-drift alerting is Phase 6.4.
- UI, CLI, and dashboards: run history, redacted diff, logs, approval, and denial UI are Phase 5.1; plan/approve/logs/unlock/rerun and JSON CLI are Phase 5.2; Prometheus metrics, Datadog/Grafana dashboards, monitors, Loki/Datadog logs are Phase 5.3.
- Auditing: actor, plan digest, source commit, time, external immutable records, retention, and durable plan/log storage are Phases 4.2-4.3.
- Operations and maintenance: semver, changelog, CRD versioning, conversion, and upgrades are Phase 7.2; maintainer/support/security ownership is Phase 7.3; runbooks and on-call ownership are Phase 6.5; capacity, PVC sizing, and cleanup are Phase 6.5; licensing is Phase 7.3; Atlantis adoption and side-by-side state safety are Phase 8.1.
- Open questions from `expectations.md`: Phase 2.2 answers whether approval applies the stored plan or replans; Phase 4.2 answers where audit data lives and how retention works; Phases 0.4, 6.5, and 7.3 name the on-call and project-maintenance owner before production readiness.

## 5. Release gates

- Gate A, architecture: product boundary, desired-state ownership, authentication, durable storage, audit retention, license, and support ownership have documented decisions.
- Gate B, safe execution: exact approved plan is applied, no automatic destroy occurs by default, one state cannot run concurrently, sensitive data is not leaked, policy failures block apply, and interrupted apply recovery is bounded and documented.
- Gate C, secure product: Entra-backed scoped authorization, namespace isolation, reference-only secrets, source and provider allowlists, pinned/verified binaries and images, signed release artifacts, and security response ownership are tested.
- Gate D, complete operator experience: API, dashboard, CLI, audit search, durable artifacts, metrics, alerts, and required GitOps integrations work end to end using the same contracts and authorization rules.
- Gate E, operable release: HA, backups/restores, capacity guidance, runbooks, Helm install/upgrade, supported version matrix, migration rehearsal, and independent disaster recovery are verified.
- Do not label the product production-ready until all five gates pass or the product owner explicitly records a time-bounded exception with an owner and risk acceptance.
