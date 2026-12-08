# Infrakube: independent product implementation plan

## Purpose and constraints

Build Infrakube as a complete, self-hostable infrastructure automation product, not just a controller or a collection of separate products. It should include the execution controller, API, dashboard, CLI, durable history, security controls, deployment packaging, and integrations needed to meet `expectations.md`. The predecessor and Stella are potential sources of ideas and migration requirements, not mandatory runtime dependencies.

This plan is based only on `expectations.md` and the product direction stated in the conversation. No existing implementation, repository layout, predecessor, or Stella code was inspected for this plan. References in the requirements to existing fields are leads to investigate, not evidence that the underlying behavior is correct. The implementation agent must first establish the real baseline and adapt proposed names and locations to it.

Do not implement this entire plan as a single change. Deliver small, reviewed, independently testable increments with a working end-to-end product at each milestone. The user asked for a plan only; this document does not authorize implementation, deployment, retirement of other products, commits, or pushes.

## Product principles

- One coherent product and release: the controller, API, web UI, CLI, documentation, and chart share the same run and authorization model. A single-cluster deployment should be useful without adopting Stella or any other separately operated product.
- Kubernetes resources express desired infrastructure configuration; runs, approvals, artifacts, and audit entries are durable records with explicit ownership. Do not let a UI, an API reconciler, and GitOps silently compete to mutate the same desired state.
- Plan once, approve the identifiable immutable plan, and apply that exact plan. A changed input, stale state, unverified artifact, or failed policy means a new plan and a new approval, not a hidden re-plan.
- Security is a prerequisite for working functionality, including local testing. No shared administrator identity, secret values in CRs, cross-tenant access, automatic destructive deletion, or unrestricted source downloads.
- Terraform and OpenTofu are distinct engines. Maintain an explicit support matrix and test the selected behavior for each; do not assume command-line, plan-file, provider, or licensing compatibility.
- Requirements naming a particular organization or vendor are supported via documented adapters and configuration, not hardcoded organization names or cloud account IDs. Compliance claims require an actual assessment and operational evidence.
- A production deployment must fail visibly and safely if required authorization, locking, policy evaluation, approved artifacts, or audit retention is unavailable. Availability must not come from bypassing those controls.

## Proposed architecture and boundaries

Use the following as a starting design, subject to the inventory and decisions in Step 1. Prefer existing, proven repository conventions and components if they can satisfy the same invariants.

1. **Cluster execution plane:** a Kubernetes controller watches stack resources, manages lifecycle and runner pods, and reports observed status. Each run has an immutable input snapshot and a unique run ID. A stack is a tenant-owned logical workspace and a Terraform state identity, not merely a resource name.
2. **Product API and service:** a versioned API exposes authorized stack and run views and actions. It owns identity mapping, approval decisions, run/audit indexing, integration delivery state, and policy configuration. A dashboard and CLI use this API; neither gets direct unrestricted cluster credentials.
3. **Durable stores:** use a transactional metadata store for run state, approvals, and a durable event outbox; use an external encrypted object store for plan files, run logs, and compliance-retained audit exports. A database record or local PVC alone is not proof of immutable external retention.
4. **Control-plane connection:** a cluster agent authenticates to the product service with a unique, revocable workload identity and verified TLS. If multi-cluster support is needed, use an outbound connection and explicit cluster registration. The service must not assume it can directly reach a private cluster.
5. **Desired-state ownership:** choose and record one owner per stack. For GitOps-managed stacks, Git is authoritative and the operator consumes the resulting CR; human actions like approval are separate from spec mutation. If direct API management is supported, it must be explicit, authorized, and observable, not silently override Git.
6. **Single-cluster product:** package the same components for a small self-hosted installation, while keeping production audit and artifact storage outside the execution cluster. A local development profile may use local substitutes, but must be clearly labeled non-production and must not weaken authentication or secret-handling defaults.

Recommended implementation defaults are a Go-based service compatible with the controller's existing language, a relational database with transactional constraints, and an S3-compatible object-store interface with an AWS implementation first. These are design proposals, not claims about existing code. Confirm the repository's existing stack, operational requirements, and owner preferences before introducing dependencies.

## Acceptance vocabulary and cross-cutting invariants

- A **stack identity** includes an installation/cluster ID, namespace, resource UID, and a stable logical stack ID. Recreating a CR with the same name must not inherit an old run or approval.
- A **state identity** canonically represents backend type, endpoint/account, bucket or equivalent, key, and workspace without including credentials. Equivalent spellings must map to the same identity; reject configurations that cannot be resolved confidently.
- A **run** records its ID, requester or trigger, stack UID and generation, engine and version, immutable source revision and source digest, provider lock-file digest, backend/workspace identity, input snapshot digest, policy revision, timestamps, state, and attempt history. Do not record secret values in this metadata.
- A **plan artifact** is a confidential, immutable byte sequence identified by a cryptographic digest and storage object version. Its manifest also binds the run, tool version, platform, source and input digests, lock file, and state context. Secret-bearing plan files are never treated as public reports.
- An **approval** records an authenticated subject, authorization scope, approve or deny decision, reason, time, run ID, exact plan digest, policy result, and source revision. A Kubernetes service account performing a write is not a substitute for the human's identity.
- The only apply input is the verified saved plan. A policy decision and approval belong to that plan digest; no other run, generation, file, or regenerated plan may reuse them.
- A **terminal result** is durable and queryable after runner pods are removed. A failed or interrupted apply with uncertain outcome remains explicitly uncertain until reconciled by an operator; it is not automatically repeated.
- Enforce tenant and role authorization on the server and at the cluster/cloud/storage boundaries. A UI visibility restriction by itself is not authorization.
- Separate Kubernetes conditions and short safe summaries from confidential plan data, raw logs, secrets, and long-lived history. Never put sensitive values in a label, metric, status field, URL, notification, or audit message.

## Milestones and dependencies

| Milestone | Outcome | Must be complete before |
| --- | --- | --- |
| M0 | Inventory, threat model, requirements matrix, architecture and ownership decisions | Choosing implementation paths or retiring predecessor components |
| M1 | Stable run model, safe state machine, isolated runner and minimal packaging | Production use of any new workflow |
| M2 | Durable artifacts, immutable audit, authorization, exact-plan approval and apply | Any human-approved or production apply |
| M3 | First complete vertical slice: API, dashboard, CLI, controller, audit and two-engine tests | Claiming an all-inclusive core product |
| M4 | Tenant isolation, policy, supply chain, GovCloud, HA and disaster recovery | Production-readiness claim |
| M5 | GitOps, GitHub, Kargo, drift, dashboards, migration and operations acceptance | Claiming all of `expectations.md` is met |

These are ordering constraints, not a directive to defer security to M4: authorization, secret protection, isolated runners, deletion safety, and audit must be built into the earliest vertical slice. Start API and UI work against stable contracts while storage and controller work proceed, but do not claim a capability before its end-to-end gate passes. In particular, Step 4's artifacts, Step 6's durable audit, and Step 7's authorization are dependencies of Step 5's production approval/apply path, even if implemented in parallel.

## Step 1: Inventory and make decisions

### 1.1 Establish the actual baseline

1. Read the root repository instructions, current branch and worktree status. Preserve unrelated user changes. Locate the controller entrypoint, API types and generated CRDs, execution scripts and task images, deployment manifests/chart, tests, CI, and release documentation.
2. For every bullet in `expectations.md`, create a traceability entry: current behavior, code and test evidence, gap, affected components, owner, dependencies, and acceptance test. Distinguish an existing field from proven semantics.
3. Reproduce the current lifecycle for one harmless Terraform resource: create, init, plan, approval if enabled, apply, rerun, delete, restart, and outputs. Record exact commands and observed artifacts in a disposable local environment, not a user's live cluster.
4. Inspect the existing approval path specifically: identify where a plan is written, how approval is represented, who may approve, what bytes apply consumes, how generation changes are handled, and whether re-planning occurs. Document the answer with tests before changing it.
5. Run the existing smallest relevant test/build/lint commands and note failures attributable to the starting state. Identify generated files and the supported generation process before editing schemas.

**Done when:** an implementer can point from every stated expectation to either verified behavior or a concrete backlog item; no existing field is marked complete on naming alone.

### 1.2 Review predecessor and Stella without assuming retirement

1. Locate and inspect available predecessor and Stella code, user-facing APIs, dashboard workflows, deployment options, storage, integrations, and data. Determine access separately; lack of access must become a documented gap rather than a guessed feature list.
2. Inventory consumers, credentials, data, and migration obligations. Classify each feature as reuse, redesign, replace, defer, or retire, with security and licensing review.
3. Prepare a compatibility and data migration plan, including ownership and rollback. Do not delete, archive, or disable Stella or the predecessor until the owner explicitly approves a separate retirement decision and migration is proven.

**Done when:** the new product has no accidental runtime dependency on a legacy product, and useful functionality and existing users have an explicit path forward.

### 1.3 Resolve decisions that affect design

1. Record a short decision for initial deployment topology, supported Kubernetes versions, whether multi-cluster is required at first release, source-of-truth mode, supported backends, engine/version matrix, and API compatibility policy.
2. Record the tenant/team/namespace ownership model, Entra claims and group-overage handling, role mappings, machine identity, and break-glass procedure.
3. Agree on retention period and jurisdiction, external audit and artifact storage, access and key ownership, legal hold, availability, backup frequency, RPO/RTO, and audit-writer permissions. Make the adopting organization's compliance owner responsible for choosing the actual period.
4. Decide who operates the controller, API, stores, integrations, and on-call response. Assign a second maintainer or document the adopter's fork-and-own decision; an agent cannot make a staffing commitment.
5. Decide the supported Terraform and OpenTofu versions, distribution mechanism, and licensing review owner. Treat Terraform's BUSL implications and provider/module licenses as legal review items, not conclusions inferred from this plan.
6. Define initial capacity assumptions: number of stacks, maximum concurrent runs, schedule frequency, log/plan sizes and retention. Use them to set measurable tests and resource budgets.

**Done when:** assumptions that cannot be resolved locally are labeled as decisions with owners and do not silently become implementation facts. Security and destructive-operation gates remain conservative until decisions are made.

## Step 2: Specify product contracts and workflow semantics

### 2.1 Design versioned domain and API contracts

1. Specify stack, run, task attempt, artifact, policy decision, approval, lock, drift observation, and audit event schemas. Include stable IDs, timestamps, actor, ownership, and correlation fields from the invariants above.
2. Publish a versioned HTTP API contract with stable error codes, pagination, filters, bounded payload sizes, idempotency keys for mutations, and explicit asynchronous-operation semantics. Define which response fields are redacted and which actions require elevated roles.
3. Define Kubernetes CR spec, status conditions, and ownership boundaries. Status should include observed generation, a current run reference, phase, reason, and safe timestamps; it must not be a substitute for durable history.
4. Define the API/agent protocol, authentication, compatibility, event sequencing, replay behavior, queue limits, and what happens when the connection is unavailable. Never interpret a lost connection, failed list, or empty response as authorization to prune managed resources.
5. Define deployment modes and source-of-truth rules in the API: read-only GitOps-managed specs versus explicit API-managed specs. Direct API edits must not be offered for GitOps-managed stacks unless they create a reviewable Git change.

**Verify:** schema compatibility tests, malformed input tests, stable error/pagination tests, duplicate request tests, and a contract test showing the UI and CLI cannot access another tenant's data.

### 2.2 Define the run state machine

1. Define explicit transitions: queued, preparing, initializing, planning, evaluating policy, awaiting approval, approved, applying, succeeded, failed, denied, canceled, stale, and apply-uncertain. Define destroy and drift as run types, not implicit side effects.
2. Specify entry preconditions and durable exit records for each transition. Use compare-and-swap or transactional version checks so duplicate reconciles and concurrent approvals cannot both advance the same run.
3. Record an immutable input snapshot before planning. Resolve mutable Git refs to a commit and capture source digest, configuration, selected engine binary digest, provider lock digest, workspace, and relevant policy revision. Track secret references and versions without storing secret values.
4. On spec, source, variable reference/version, engine, lock file, backend/workspace, policy, or plan change, invalidate a pending approval and require a new run. At apply time still rely on the engine's own stale-state validation; a hash cannot prove remote state has not changed.
5. Define cancellation carefully: queued and pre-apply operations may be canceled safely; a running apply may have partially changed infrastructure and must become uncertain if interrupted.
6. Define behavior for controller restart, leader change, duplicate events, unavailable stores, failed writes, and lost pod status. Every transition must be idempotent and recoverable without repeating a potentially completed apply.

**Verify:** table-driven transition tests include invalid transitions, duplicate and concurrent requests, stale approvals, resource recreation, and crash after each durable write.

## Step 3: Build a safe execution foundation

### 3.1 Isolate runners and their privileges

1. Derive controller and runner permissions from observed API calls; remove wildcard permissions where possible. Give each stack a dedicated service account and a separate, least-privilege cloud identity. For AWS, provision or reference one IRSA role per stack and validate the role's OIDC subject and audience.
2. Apply pod security controls compatible with the selected engine: non-root user, no privilege escalation, dropped capabilities, seccomp, resource requests/limits, bounded execution time, and read-only root filesystem with explicitly writable work directories where possible.
3. Scope access to Secrets, ConfigMaps, storage, and Kubernetes backend objects. If Kubernetes cannot express exact object-scoped create permissions, isolate namespaces or use a broker rather than claiming `resourceNames` restricts all create operations.
4. Prevent users from injecting arbitrary privileged images, sidecars, mounts, service accounts, commands, or network settings via a CR. Inventory existing extension mechanisms, then gate any retained custom execution capability behind administrator-approved policy and explicit documentation.
5. Enforce egress using infrastructure that actually supports the selected policy model. Kubernetes NetworkPolicy alone is not an FQDN allowlist; use an approved proxy, firewall, or DNS-aware enforcement where required.

**Verify:** generated pod and RBAC tests, admission denial tests, a representative namespace-isolation test, and a runner test proving it cannot use another stack's service account, cloud role, Secret, or output target.

### 3.2 Implement safe deletion and lifecycle defaults

1. Make resource deletion preserve infrastructure by default, including when a resource has never specified a deletion flag. Verify how the existing `ignoreDelete` field and its serialization/defaulting actually behave before changing them.
2. Define explicit destroy intent as an authenticated, authorized, auditable operation. Generate a destroy plan, evaluate policy, obtain human approval, and apply the exact approved destroy plan. Resource deletion alone must never create that intent.
3. Design a backwards-compatible migration for existing CRs, paying particular attention to absent versus explicit boolean values, API defaulting, stored objects, finalizers, and existing GitOps manifests. Announce intentional behavior changes instead of silently reinterpreting a stored false value.
4. Specify finalizer and cleanup behavior for active, canceled, failed, and uncertain runs. Keep required audit and artifacts even after the CR or pod is gone.

**Verify:** default, explicitly preserve, explicitly destroy, old stored CR, finalizer, controller restart, and stale approval cases for both supported engines. No unapproved CR deletion invokes destroy.

### 3.3 Bounded scheduling, retries, and recovery

1. Establish queue and per-cluster/per-tenant concurrency limits. Record attempts, timeouts, next retry time, and terminal reason; use capped exponential backoff with jitter for transient failures.
2. Retry safe reads and pre-apply stages only when classified as transient. Never blindly retry an apply after a pod disappears, times out, or returns an ambiguous result.
3. For an interrupted apply, retain the prior plan, logs, state/lock metadata, and run record; expose an `apply-uncertain` condition and block subsequent mutation of that state. Provide a reasoned recovery action that inspects the backend and creates a fresh plan when appropriate.
4. Ensure job/pod creation is idempotent using durable IDs and ownership checks. Reconcile from actual persisted state, not an in-process lock or a presumed successful previous API call.

**Verify:** kill or restart the runner and controller at each phase, inject API conflicts and storage outages, and confirm bounded attempts, no hot loop, no duplicate apply, and a visible actionable failure.

## Step 4: State locking and durable plan artifacts

### 4.1 Serialize operations on the same state

1. Define canonical state identity for each supported backend. Include the workspace and account/endpoint scope; exclude credentials. Establish explicit normalization rules and tests for aliases and equivalent backend configurations.
2. Acquire a durable product-level lock before starting a plan or apply that must be serialized, and continue to use the engine's native backend locking. The product-level lock must cover the approval gap and be visible in the run history.
3. Choose a coordination scope that includes all Infrakube clusters allowed to use the same state. A Kubernetes Lease in one cluster is insufficient for two independent clusters. If a global coordinator cannot be reached, queue or fail closed; never silently fall back to a local lock.
4. Specify lock ownership, fencing or equivalent stale-holder protection, heartbeat, expiry, and takeover rules. An expired lease does not prove a runner stopped; never let a new apply proceed while the prior apply's outcome is uncertain.
5. Honor S3/DynamoDB backend locking and its configured alternatives without disabling native locks. Third-party tools such as Atlantis must also honor the backend lock; define operational ownership rules for the approval gap because a product-specific lock alone cannot govern external writers.
6. Add an authorized, reason-required unlock workflow showing the state identity, lock holder, age, and hazards. Require confirmation and an audit record. Never automatically force-unlock native state locks.

**Verify:** two CRs targeting one state, two controller replicas, two registered clusters, duplicate lock requests, expired holder with live runner, backend contention, and external writer scenarios. Exactly one mutation proceeds.

### 4.2 Make plans immutable and retrievable

1. Have the selected engine create a saved plan file in an isolated run workspace. Build a manifest with the run identity, immutable inputs, tool version/platform, policy revision, and SHA-256 digest of the actual bytes.
2. Store the file in an encrypted, access-controlled external object store using a unique run-scoped key and immutable version or write-once policy. Treat the full plan and any JSON representation as potentially secret-bearing.
3. Upload and verify the digest before publishing the plan as ready. Record the object version and digest transactionally in run metadata; reject partial uploads and orphaned records, and reconcile incomplete uploads safely.
4. Fetch the exact object version for policy and apply; recompute the digest immediately before each use. Protect the file from replacement between verification and execution by using a private per-run workspace and controlled permissions.
5. Pin the tool and required providers for the apply environment. Validate any engine-specific constraints on applying a saved plan across pods, paths, architectures, and versions; preserve or reconstruct the compatible workspace without embedding credentials in artifacts.
6. Retain plans independently of pod and PVC cleanup. Define retention, encryption key ownership, deletion after retention, and authorized retrieval; do not put raw plan bytes in Kubernetes status, PR comments, or application logs.

**Verify:** delete the planning pod and PVC, retrieve the artifact in a new runner, and apply successfully in a disposable environment. Tampering, missing versions, changed tool/platform, corrupt uploads, and wrong run IDs must all block apply.

## Step 5: Policy, approval, and exact-plan apply

### 5.1 Enforce source and provider policy

1. Define administrator-managed allowlists for module hosts, repository paths, protocols, immutable references, provider registries, and mirrors. Parse actual source syntax rather than using substring checks.
2. Validate every download path, including go-getter-style schemes, nested modules, redirects, provider discovery, and module dependencies. Pair validation with network restrictions; a CR-only allowlist cannot constrain a malicious provider process by itself.
3. Require a reviewed `.terraform.lock.hcl` or the supported engine equivalent at plan time. Run initialization in read-only lock-file mode where supported, verify recorded checksums against approved distributions, and reject implicit upgrades or missing locks.
4. Resolve module refs to immutable commits and retain the resolved digest for the run. Make lock updates explicit and reviewable through Git.

**Verify:** allowed and denied hosts, URL encodings, redirects, nested module sources, missing/modified lock files, unapproved registry, and changed provider checksum. No rejected source is fetched or applied.

### 5.2 Evaluate policy against the saved plan

1. Produce the engine's structured plan from the exact stored plan in a restricted environment. The JSON plan may contain sensitive values: keep it in protected storage or memory and never expose it as a general API response.
2. Evaluate an administrator-selected OPA or Conftest bundle; record the bundle digest/version, input plan digest, decision, time, and safe diagnostic summary. Check policy before approval so approvers review the actual gated plan.
3. Treat deny, missing policy, evaluator crash, timeout, malformed output, or stale policy as blocked. Only a successful policy result for the current plan digest can proceed to approval.
4. Define policy update semantics: if the required policy changes after approval, invalidate the approval and reevaluate the plan or require a new plan according to the policy contract; do not silently reuse a stale decision.

**Verify:** pass, deny, timeout, unavailable evaluator, modified policy bundle, sensitive policy input, and attempts to bypass policy through retry or a destroy workflow.

### 5.3 Record human approval and execute the exact artifact

1. Require human approval for the normal plan/apply flow described in `expectations.md`; require it for destroy as well. If a future automation exception is introduced, it must be explicitly opted in, independently authorized, policy-governed, and auditable.
2. Present the approver a safe plan summary, stack/cluster, source commit, engine version, policy decision, plan digest, creation time, and relevant expiry. Obtain the actual authenticated subject and role from the identity system.
3. Persist approve or deny atomically against the pending run and plan digest, with an audit event. Enforce one valid final decision or an explicitly designed multi-approver quorum; duplicate HTTP requests must not create conflicting outcomes.
4. Before apply, recheck authorization-relevant conditions, policy freshness, run and resource UID/generation, lock ownership, artifact version and digest, tool version, and audit availability. Consume the approved artifact directly with the engine's saved-plan apply command; do not plan again.
5. If the engine reports stale state or any binding differs, mark the run stale and require a new plan and approval. Do not overwrite or reuse the old approval.
6. Record the exact digest passed to apply, source revision, actor, start/end timestamps, engine result, and safe error category in the immutable audit trail.

**Verify:** demonstrate that plan A is approved and exactly plan A is passed to the actual process. Test modified bytes, swapped object, new generation, policy change, stale state, denial, two simultaneous approvals, approval expiry, replay, and audit-store failure. All must block unauthorized or incorrect apply.

## Step 6: Durable history, audit, logs, and sensitive data

### 6.1 Build the audit pipeline

1. Define append-only audit events for authentication, authorization failures, run creation and transitions, policy decisions, approvals, apply start/end, destroy, unlock, configuration changes, and administrative actions.
2. Use a transactional outbox or equivalent to couple the state change and audit intent, with unique event IDs, idempotent delivery, ordering rules, bounded retries, and explicit lag/error metrics. A network publish performed best-effort after a state change is not durable audit.
3. Export audit records outside the execution cluster to a store with immutable retention controls such as object lock/WORM, versioning, separation of duties, and restricted deletion. An append-only database table or hash chain alone does not prevent a privileged administrator from rewriting history.
4. Specify a durable buffer, maximum backlog, and behavior on outage. Do not start a new privileged operation if its required audit record cannot be durably committed under the approved retention contract. Surface degraded state and alert; do not hide dropped records.
5. Test retention and restore against the adopter's actual compliance requirement. The compliance owner selects the period; operators own configuration, monitoring, export, backup, and restoration.

**Verify:** audit record includes actor, decision, plan hash, commit and time; duplicate delivery yields one logical event; pod and cluster deletion do not remove retained records; normal operators cannot modify/delete retained events; export failure blocks or queues privileged actions according to the contract.

### 6.2 Handle secrets, plan views, outputs, and logs safely

1. Accept secret references rather than secret values in CRs. Support Kubernetes Secrets provisioned by External Secrets and approved Secrets Manager integrations; validate namespace, ownership, and access. Do not include resolved values in metadata, events, or diagnostic output.
2. Treat engine plan files, state, provider output, and raw task logs as sensitive by default. Terraform's sensitivity annotations are useful but incomplete; arbitrary provider or script output can contain secrets that are not marked sensitive.
3. Define a safe presentation pipeline: show an allowlisted structured plan summary with sensitive fields omitted; reject unknown or unparseable fields by default. Restrict any raw diagnostic log access and storage; do not promise perfect generic redaction of arbitrary bytes.
4. Where secret scrubbing is used, apply it before stdout, durable ingestion, UI, PR, and alert sinks; handle multiline/encoded secrets and concurrent streams as far as the defined threat model permits. If safe output cannot be established, suppress it rather than publishing raw output. Document limitations and a safe diagnostic escalation procedure.
5. Preserve output publication through Secrets and non-sensitive ConfigMaps, respecting include/omit settings and ownership. Only explicitly verified non-sensitive outputs may be exposed in status or ConfigMaps; sensitive outputs must use Secrets or an approved secret store.
6. Send structured logs to Loki and Datadog with stack, team, cluster, commit, run, and task context as appropriate. Define label cardinality and tenant access; keep secret values, raw state, and plan contents out of labels and messages. Retain logs externally independent of pod cleanup.

**Verify:** inject recognizable secret canaries in inputs, outputs, provider diagnostics, plan data, and multiline logs; inspect CR status, API responses, logs, event payloads, PR comments, alerts, and metrics. Ensure unrecognized or unsafe output is suppressed, not silently exposed. Test both sensitive and non-sensitive output paths.

## Step 7: Authentication, authorization, and tenant isolation

### 7.1 Implement Entra SSO and team RBAC

1. Integrate Entra via standard OIDC authorization code flow with PKCE for interactive clients. Validate issuer, audience, signature, expiration, nonce, and redirect URIs; handle group-overage claims through a least-privilege supported lookup or fail closed.
2. Map immutable identity/group IDs to product teams and scoped roles. Define viewer, runner/operator, approver, and administrator permissions explicitly, including who may request plans, approve, deny, unlock, destroy, view artifacts, and change policy.
3. Apply authorization on every API endpoint and integration action using organization, cluster, namespace, and stack scope. Do not use shared admin accounts; audit identity mapping changes and privileged actions.
4. Protect browser sessions with secure cookies, CSRF defenses, short lifetimes, logout/revocation, and rate limits. Use short-lived machine credentials for CLI and agents; never put tokens in URLs or logs.
5. Provide an auditable break-glass path owned by the operator, with explicit limitations and post-use review.

**Verify:** valid/invalid tokens, missing groups, group overage, expired sessions, role changes, cross-tenant access, CSRF, CLI auth, and independently authenticated approver identity.

### 7.2 Enforce isolation at admission and runtime

1. Map each namespace/stack to an owning team and approved backend identities, cloud role ARNs, Secret references, source policies, and output destinations. Store policies in an administrator-controlled location ordinary tenants cannot mutate.
2. Implement validating admission using a webhook or a supported Kyverno policy bundle. Deny cross-namespace secret references and unapproved backends, IAM roles, service accounts, output targets, or privileged execution settings.
3. Enforce the same invariants in the controller/runner and cloud IAM/storage policies. Admission can validate only what it can reliably observe; backend HCL, dynamic variables, and transitive downloads may require a trusted structured configuration and runtime checks.
4. Bind each IRSA role to the correct cluster OIDC provider and stack service account; prevent role substitution and avoid a shared broad role. Apply least privilege to the artifact and audit stores too.
5. Define webhook availability and failure policy. Production must fail closed for safety-critical validation; upgrades must avoid a deadlock that prevents recovery.

**Verify:** team A tries each route to team B's backend, IRSA role, Kubernetes Secret, artifact, and output target, including direct CR creation and API requests. Each is denied at the appropriate boundary and creates a safe audit event.

## Step 8: Complete the first-party API, dashboard, and CLI

### 8.1 Build the product API and run history

1. Implement the Step 2 contract with durable metadata, artifact references, identity checks, and idempotent state transitions. Provide list/get stack, run, task, policy, approval, audit, and connectivity endpoints.
2. Implement plan, approve, deny, rerun, and guarded unlock actions. Each returns a stable operation ID and explicit result or pending state. Clients must not be able to write controller-owned status or forge approval identities.
3. Support agent reconnect, event replay, and reconciliation with cursor/sequence checks. Distinguish observed cluster state from requested action and show stale/offline status rather than inventing success.
4. Add readiness and health endpoints, timeouts, request size limits, pagination, concurrency limits, service-to-service authentication, and sanitized structured error reporting.

**Verify:** API contract and database integration tests cover all roles, idempotency, concurrent requests, outage/reconnect, stale data, error paths, and audit coupling.

### 8.2 Build the web experience

1. Implement stack inventory, run history, current state, plan diff summary, logs, policy findings, and audit detail using the product API. The UI is read-only except for specifically authorized approve and deny actions.
2. Show what is being approved: cluster/namespace/stack, commit, digest, tool, policy result, creation time, and whether the plan is stale. Require a reason on deny and an explicit confirmation for approval.
3. Render data as text or safe structured components, not executable HTML. Provide clear loading, empty, unauthorized, expired-session, stale, disconnected, and failed states; meet keyboard and screen-reader accessibility requirements.
4. Never trust hidden buttons as access control. The API must reject the same action if called directly without the right role.

**Verify:** browser tests with viewer and approver identities cover run browsing, safe plan rendering, log access, approve/deny, stale plan, cross-team denial, and outage messages.

### 8.3 Build the CLI or kubectl plugin

1. Implement `plan`, `approve`, `deny`, `logs`, `unlock`, and `rerun`, plus useful stack/run discovery. Use the same API, identity, authorization, audit, and state machine as the web UI.
2. Provide `--output json`, documented versioned fields, deterministic nonzero exit codes on errors, and suitable pagination/streaming for automation. Include correlation IDs in errors without disclosing secrets.
3. Require an explicit run ID and plan digest for approval; for unlock, show the current holder and require a reason and explicit confirmation. Never automatically break a backend lock or re-plan while approving.
4. Provide a noninteractive authentication mechanism with short-lived scoped credentials; do not store long-lived plaintext shared admin credentials.

**Verify:** scripted JSON parsing, denial/error exit codes, expired credentials, concurrent actions, reason/confirmation enforcement, and audit records through CLI integration tests.

## Step 9: Drift, metrics, and alerting

### 9.1 Schedule and report drift

1. Add per-stack drift schedules with validated intervals, time zones where applicable, jitter, bounded concurrency, and an explicit enable/disable flag. Scheduling must survive controller restart without duplicate runs.
2. Run a read-only plan against the configured backend using the same source, credentials, locks, provider lock, policy controls, and safe artifact/log handling as normal execution.
3. Distinguish no drift, drift detected, and failed/unknown. Persist the observation and safe diff, report conditions and metrics, and alert on prolonged drift or repeated failed checks.
4. Default to no automatic apply. If the stack explicitly opts in, require a separately defined policy, authorization, safety controls, audit trail, and clear documentation; never treat opt-in as permission to bypass state locking or policy.

**Verify:** fake-clock tests for schedule, missed tick, restart, overlapping runs, no-drift/drift/error, alert resolution, and absence of automatic apply without explicit opt-in.

### 9.2 Ship observability assets

1. Expose Prometheus metrics for run duration, failures, drift, queue depth, approval wait time, active locks, retry count, and audit/artifact export failures. Define histogram buckets and bounded label sets; do not label metrics with unbounded stack names, commits, secrets, or user IDs.
2. Add alert rules for failed applies, prolonged drift, stuck approvals, lock contention, audit/retention failure, agent disconnection, and controller crash loops. Map each alert to a runbook and owner.
3. Ship Grafana and Datadog dashboards/monitors with the chart, version them with metric contracts, and provide installation examples. Deliver structured logs to Loki and Datadog using supported collectors and tenant restrictions.
4. Set defaults from the capacity decisions in Step 1, but make thresholds configurable without changing source. Ensure dashboards distinguish unavailable data from zero failures.

**Verify:** instrumented test runs produce correct metric changes; dashboard/monitor definitions validate; synthetic failures trigger and resolve alerts; no secret values appear in telemetry.

## Step 10: GitOps and ecosystem integrations

### 10.1 Argo CD

1. Publish custom resource health checks using stable conditions: progressing, degraded, healthy, and awaiting approval. Define what an approval wait means for health and sync progression.
2. Document sync-wave ordering for CRDs, admission, controller, secrets, and stacks. Ensure Argo does not fight controller-owned status or defaulted fields; configure narrowly scoped ignore-differences only where necessary.
3. Test an Argo-managed stack through apply, approval wait, failure, and recovery without an infinite sync loop.

**Verify:** fixture-based health tests and an integration install show the expected health and no status drift.

### 10.2 Kargo

1. Provide an example promotion path for immutable module refs from staging to production and GovCloud, with environment-specific policy, credentials, and endpoint configuration.
2. Add a verification step that reads the exact expected stack generation, source revision, run ID, and apply result from the API or status. Do not accept success from an older run or a different environment.
3. Stop promotion on failure, denied approval, stale status, missing results, or policy rejection; document how to resume.

**Verify:** promotion fixture succeeds only for the matching completed apply and fails for stale, failed, and cross-environment results.

### 10.3 GitHub and Renovate

1. Use a minimally privileged GitHub App or equivalent scoped identity; validate webhook signatures, repository/installation ownership, delivery IDs, and replay handling.
2. Associate each PR plan with the exact repository, PR, commit SHA, stack, and run. Publish a safe redacted plan summary and authenticated product link; update a named commit check suitable for branch protection.
3. Define separate outcomes for plan, policy, approval, and apply where needed. A stale plan or different commit must never set a successful required check for the current head.
4. Provide Renovate configuration/examples for `terraformVersion`, module refs, and image digests, including lock-file updates and the approved source policy. Verify suggested updates are reviewable and do not silently unlock providers.

**Verify:** webhook authentication/replay tests, changed PR head, fork/permission cases, policy failure, safe comments, required-check lifecycle, and a sample Renovate update.

### 10.4 Backstage and organizational notifications

1. Provide a `catalog-info` example and a documented relation between a Backstage component and an Infrakube stack. Link to the authenticated stack/run view, not a public artifact URL.
2. Provide configurable alert routing for failed applies and prolonged drift, with a generic delivery interface and a documented adapter for the adopting organization's alerting system.
3. Ensure notification payloads contain stack/team/cluster/run identifiers and safe summaries, never secret output or raw plan data.

**Verify:** a sample catalog entry resolves to the correct authorized run and synthetic alerts route, deduplicate, and resolve correctly.

## Step 11: Supply chain, GovCloud, and distribution

### 11.1 Secure builds and releases

1. Inventory all controller, API, UI, runner, plugin, and init images and binaries. Pin production image references to immutable digests and pin build inputs and tool versions.
2. Generate SBOMs and provenance for each released image, sign the resulting digests, and document verification and key/identity trust configuration.
3. Integrate Trivy and Wiz scans into the release process where credentials/services are available. Define what clean means, how exceptions are approved and expire, and how scan results are retained; do not claim a Wiz result without running it.
4. Publish a security disclosure process and an owner-approved CVE triage/remediation SLA or target. A code change alone cannot create a staffed SLA.
5. Verify Terraform/OpenTofu binaries and providers using trusted checksums/signatures. Avoid mutable runtime downloads; if an approved mirror is used, enforce integrity and provenance.

**Verify:** CI builds and signs artifacts, emits SBOM/provenance, rejects a bad signature or vulnerable artifact under policy, and operators can verify the exact deployed digest.

### 11.2 Provide a GovCloud-compatible profile

1. Enumerate every outbound dependency: identity, STS, backend, secrets, modules, providers, container images, telemetry, audit store, and time/CA services. Make endpoints configurable and provide an explicit approved endpoint list.
2. Mirror required images to ECR and providers/modules/binaries to approved private mirrors. Pin mirrored artifacts by digest/checksum and test installation and execution without contacting public registries.
3. Configure and verify FIPS endpoints and cryptographic modules for the actual platform and selected dependencies. Do not imply that selecting a FIPS endpoint or shipping a profile alone confers FedRAMP authorization.
4. Enforce the allowlist with real network controls and document DNS, proxy, certificates, and failure behavior. Disable unapproved telemetry or update checks.

**Verify:** run a representative deployment with public egress denied and only listed endpoints permitted; inspect network logs and confirm expected operations succeed and unauthorized endpoints fail.

## Step 12: HA, capacity, upgrades, and disaster recovery

### 12.1 Controller and service availability

1. Run multiple controller replicas with leader election, explicit leader handoff and fencing for work, health/readiness probes, safe rolling updates, resource limits, and disruption budgets. Ensure non-leader services do not duplicate work.
2. Make API and worker replicas safe with shared durable state and idempotent requests. Define failure behavior for database, object store, agent link, and identity provider separately.
3. Test Kubernetes upgrade and leader loss during plan, approval wait, and apply. A live apply must not be duplicated when a new leader appears.

**Verify:** multi-replica local cluster tests, leader termination, rolling upgrade, service restart, and dependency outage tests preserve run integrity and report degraded conditions accurately.

### 12.2 Capacity and storage lifecycle

1. Measure pod-per-run CPU, memory, startup latency, filesystem growth, and API request volume using the stack count and concurrency targets from Step 1.
2. Define namespace quotas, queue/backpressure limits, per-run timeouts, PVC sizing, and cleanup eligibility. Inspect `persistentVolumeSize` and `cleanupDisk` behavior before relying on them.
3. Ensure cleanup never deletes a live workspace, an unexported plan/log/audit record, or evidence needed for uncertain-apply recovery. Show retention and storage exhaustion warnings.

**Verify:** load test at the agreed stack count and concurrency, cleanup during concurrent runs, full-volume behavior, and preservation of externally retained evidence.

### 12.3 Disaster recovery and runbooks

1. Document backup/restore for metadata, artifacts, encryption keys, configurations, identity mappings, and cluster registrations. Exercise restoration into an isolated environment and measure RPO/RTO.
2. Document how to make an emergency infrastructure fix when the cluster hosting Infrakube is down: establish ownership and approval, use the correct pinned engine and provider locks, connect to the existing backend, respect native locks, capture commands/results and audit evidence, and reconcile with Infrakube afterwards.
3. Document lock inspection and force-unlock as a last resort: prove the prior process is no longer active, verify the state and backend lock owner, obtain authorization, record the reason, then use the engine/backend's supported unlock mechanism.
4. Provide runbooks for stuck runs, apply-uncertain state, held locks, failed approvals, crash loops, failed audit export, full PVC, lost agent connectivity, credential rotation, and restore. Name the responsible on-call team and escalation owner.

**Verify:** conduct a tabletop and a real isolated restore/failover exercise, including an out-of-cluster emergency plan and safe recovery from an interrupted apply.

## Step 13: Package and release the product

1. Ship a chart that installs compatible versions of controller, API, UI, admission, RBAC, network policy, metrics, and required configuration. Include Grafana and Datadog assets and examples for external audit/artifact storage and Entra.
2. Provide a safe, documented bootstrap for first administrator and cluster registration. Use production-ready secure defaults; label local demo substitutions and explain what they do not prove.
3. Establish semver, changelog, supported Kubernetes/engine versions, release notes, signed artifact references, and a version compatibility matrix covering controller, agent, API, CLI, UI, chart, and CRDs.
4. Plan CRD versioning and conversion webhooks before incompatible schema changes. Test storage version migration, bidirectional conversion for supported versions, existing CR behavior, webhook availability, upgrade ordering, and rollback limitations.
5. Provide install, upgrade, rollback, backup, maintenance, and uninstall documentation. Uninstall must not destroy managed infrastructure or erase independently retained audit records by default.
6. Record the maintainer/on-call decision and licensing decision from Step 1. Do not call the project indefinitely maintainable until a human owner has accepted that responsibility.

**Verify:** clean install, upgrade from each supported prior release, rollback within the documented boundary, CRD conversion, chart rendering/lint, and uninstall with infrastructure preservation in a disposable cluster.

## Step 14: Migrate from Atlantis and predecessor products

### 14.1 Atlantis adoption without infrastructure churn

1. Create a read-only inventory/preflight that maps Atlantis projects, repositories, module refs, workspaces, backends, state keys, provider lock files, variables, credentials, policies, approvals, and ownership to Infrakube configuration.
2. Use the existing backend and state where possible. Do not run `terraform import` or rewrite state merely to adopt an existing remote state; distinguish adoption of existing state from importing unmanaged resources.
3. For each stack, compare backend/workspace identity, state lineage and serial, engine/provider versions, module commit, and input settings. Run a plan-only validation and investigate any unexpected changes before ownership transfer.
4. Support both systems in the estate, and where side-by-side on one stack is required, define a single authorized writer and a controlled handoff. Both must honor native backend locking; a plan from one system can become stale after the other writes. Never allow two simultaneous apply owners or share an approval across systems.
5. Cut over one stack at a time, preserve audit evidence, define rollback, and verify a no-op plan or explicitly reviewed expected diff before enabling writes.

**Verify:** a disposable Atlantis-style fixture retains the same state lineage and serial, produces an expected/no-op plan, rejects simultaneous writers, and can transfer ownership back without resource churn.

### 14.2 Predecessor and Stella transition

1. Convert the Step 1 inventory into a feature-by-feature migration matrix, including user-facing API compatibility, authentication, deployment configuration, and data retention.
2. Implement import/export or compatibility adapters only where actual consumers or data require them. Validate identity mapping, audit provenance, object ownership, and rollback before declaring a migration complete.
3. Communicate deprecations and dates with the owner. Decommission any old service or data only through a separately approved retirement procedure after equivalent workflows and retained data are proven.

**Verify:** a fresh Infrakube deployment works without Stella, and each migrated consumer or dataset has an exercised cutover and rollback or an explicitly approved retirement.

## Step 15: End-to-end verification and release acceptance

1. Build a test pyramid using existing project tooling: unit tests for validation/state transitions, integration tests against Kubernetes and durable stores, API/CLI contract tests, browser tests, and disposable-cluster end-to-end tests with small real Terraform and OpenTofu modules.
2. Add a single representative vertical-slice scenario: sign in as a team user, create or sync a stack, produce and persist a plan, evaluate policy, inspect the safe diff, approve as an authorized human, apply the exact saved bytes, inspect outputs/logs/audit, delete the runner pod, and recover the same history.
3. Add negative scenarios: cross-tenant access, denied policy, secret in diagnostics, changed or stale plan, missing lock file, unauthorized source, audit outage, storage corruption, concurrent same-state runs, lost leader, pod death mid-apply, and delete without destroy intent.
4. Run integration-specific acceptance for Argo, Kargo, GitHub checks, Renovate examples, Backstage links, alerting, air-gapped/GovCloud networking, and Atlantis handoff. Keep paid-cloud or organization-dependent tests separately gated, but do not report those requirements as verified until actually exercised.
5. Verify release artifacts, chart install/upgrade, retention configuration, immutable audit export, restore, runbooks, maintainer ownership, and on-call handoff with the responsible humans.
6. Maintain an acceptance matrix with links to test results and operating evidence for every `expectations.md` bullet. Track open risks with an owner and expiry; only the product and security owners can accept a production exception.

**Release gate:** no unresolved critical authorization, tenant isolation, secret exposure, exact-plan, concurrent-state, destructive-delete, or audit-retention defect. Report untested external integrations and compliance responsibilities explicitly rather than treating test doubles as proof.

## Requirement traceability

| Requirement | Implementation and evidence |
| --- | --- |
| Entra SSO and PD-team RBAC | Steps 1.3, 7.1 and 8; identity and cross-team authorization tests |
| Per-workspace IRSA and service-account annotations | Steps 3.1 and 7.2; per-stack IAM and isolation tests |
| Secrets Manager/External Secrets, no inline secrets | Step 6.2; reference-only validation and leakage tests |
| Sensitive plan, log and status handling | Steps 4.2, 6.2 and 8; canary and fail-closed presentation tests |
| Tenant isolation and admission | Step 7.2; admission, RBAC, cloud and storage denial tests |
| Signatures, SBOM, digest pins, Wiz/Trivy, CVE and disclosure | Step 11.1; release evidence and human-owned response process |
| GovCloud approved egress, FIPS endpoints and ECR mirrors | Step 11.2; restricted-network validation and documented dependencies |
| Module/provider allowlists and lock file enforcement | Step 5.1; source, redirect, lock and checksum tests |
| OPA/Conftest policy before apply | Step 5.2; deny/error/stale-policy tests |
| Exact approved plan, no re-plan | Steps 2.2, 4.2 and 5.3; real process invocation and tamper tests |
| One run per state and S3/DynamoDB locking | Step 4.1; concurrent cluster and external-writer tests |
| Scheduled drift and alerting; no default auto-apply | Steps 9.1-9.2; scheduler and alert tests |
| Mid-apply recovery and lock-break procedure | Steps 3.3, 4.1 and 12.3; failure-injection and runbook exercise |
| Bounded retries and backoff | Step 3.3; failure classification and retry-limit tests |
| Delete preserves infrastructure by default | Step 3.2; deletion, finalizer and migration tests |
| Controller HA, resource limits, upgrades | Steps 12.1 and 13; leader failover and upgrade tests |
| Cluster-down disaster recovery | Step 12.3; isolated recovery exercise |
| Argo CD health, waves and status | Step 10.1; health fixtures and GitOps integration test |
| Kargo environment promotion and verification | Step 10.2; exact-run promotion test |
| GitHub plan summary and required checks | Step 10.3; webhook, redaction and stale-commit tests |
| Outputs via Secrets or ConfigMaps | Step 6.2; sensitive/non-sensitive output tests |
| Renovate version, module and image updates | Step 10.3; example update verification |
| Backstage registration and run link | Step 10.4; catalog and authorization test |
| Failed-apply and prolonged-drift alerting | Steps 9.2 and 10.4; synthetic alert routing |
| Web history, plan diff, logs, approve and deny | Step 8.2; role-scoped browser tests |
| CLI plan, approve, logs, unlock, rerun, JSON | Step 8.3; CLI contract and audit tests |
| Prometheus metrics and Datadog/Grafana assets | Step 9.2; metrics and dashboard validation |
| Structured Loki/Datadog logs | Steps 6.2 and 9.2; ingestion, labeling and redaction tests |
| Immutable external audit with actor, hash, commit, time and retention | Step 6.1; write-once storage and retention/restore evidence |
| Durable plans and logs independent of pod cleanup | Steps 4.2 and 6.2; pod/PVC deletion tests |
| Semver, changelog, CRD conversion and upgrade | Step 13; version matrix and upgrade tests |
| Maintainer/fork ownership and on-call | Steps 1.3, 12.3 and 13; explicit human acceptance |
| Runbooks, capacity, PVC sizing and cleanup | Steps 12.2-12.3; load, cleanup and recovery exercises |
| Terraform BUSL versus OpenTofu | Steps 1.3 and 13; recorded licensing decision and engine matrix |
| Atlantis migration without churn and side-by-side operation | Step 14.1; state continuity and single-writer handoff test |

## Answers to the open questions

- **Does approval currently apply the saved plan or re-plan?** Unknown from `expectations.md` alone. Step 1.1 must trace and test the current behavior. The target behavior is unambiguous: apply the exact verified approved artifact and never re-plan under the same approval.
- **Where does audit data live, and who owns retention?** The target is an externally stored, access-controlled, immutable-retention audit stream with durable metadata and monitored export. The adopter's compliance owner chooses retention and legal-hold policy; the named operations team owns implementation, access, monitoring, and restore. These people and actual retention periods must be assigned, not assumed.
- **Who owns on-call?** Not established by the requirements. Step 1.3 must record a named team and escalation path; until then, production-readiness acceptance remains blocked.
