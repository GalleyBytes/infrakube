# Infrakube as a Terraform operator: requirements

## Goal

Define everything YourOrganization would require before running Terraform through [Infrakube](https://github.com/GalleyBytes/infrakube) (a Kubernetes controller that runs `init`, `plan`
 and `apply` as pods from a `kind: Terraform` resource).

## Framing

Infrakube is a pre-release open source project (`v1.0.0-dev3`, single maintainer, Apache 2.0), not a vendor. Vendor controls such as a SOC 2 report or a support SLA do not apply;
 each requirement below is judged as "can YourOrganization run and own this component indefinitely". Items marked (exists) have a matching field or feature in the current CRD and still
need verification of behavior.

## Security and compliance

- SSO through Entra with RBAC mapped to PD teams; no shared admin credentials.
- Least-privilege cloud auth per workspace: one IRSA role per stack, never a shared role with broad permissions. (exists: `irsa`, `serviceAccountAnnotations`)
- Secrets sourced from Secrets Manager or External Secrets, never inline in the CR.
- Sensitive values scrubbed from plan output, logs and status.
- Tenant isolation: a namespace cannot reference another team's backend, IAM role or secrets. Enforced by admission policy (Kyverno or a webhook).
- Supply chain: signed images, SBOM, pinned digests, clean Wiz and Trivy scans, a CVE remediation SLA and a security disclosure process.
- FedRAMP GovCloud support: no outbound calls outside approved endpoints, FIPS endpoints, images mirrored into ECR.
- Allowlist of module sources (go-getter fetches arbitrary URLs) and provider registries.
- `.terraform.lock.hcl` honored and enforced on every run.
- Policy as code (OPA or Conftest) evaluated against the plan before apply, with failures blocking apply.

## Robustness and correctness

- Plan, human approval, then apply of the exact approved plan file, never a re-plan. (exists: `requireApproval`; verify the applied plan matches the approved one)
- One run per state at a time; locking compatible with the S3 and DynamoDB backend.
- Scheduled drift detection with alerting; no automatic apply of drift unless opted in per stack.
- Recoverable state when a pod dies mid-apply, plus a documented lock-break procedure.
- Bounded retries with backoff; a failing run never hot-loops against cloud APIs.
- Deleting a CR never destroys infrastructure unless explicitly requested. (exists: `ignoreDelete`; should default to on)
- Controller HA: multiple replicas, leader election, resource limits, survives cluster upgrades.
- Disaster recovery: a documented way to apply infrastructure fixes when the cluster hosting the operator is down.

## GitOps and integrations

- Argo CD: custom health checks for the CRD (progressing, degraded, awaiting approval), sync wave compatibility, no diff fights over `status`.
- Kargo: promotion of module refs across staging, production and GovCloud, with a verification step that reads apply results.
- GitHub: plan output posted on the PR and commit statuses usable as required checks.
- Outputs exposed to consumers through Secrets or ConfigMaps. (exists: `outputsSecret`, `writeOutputsToStatus`)
- Renovate can bump `terraformVersion`, module refs and images in CRs.
- Backstage `catalog-info` registration and run status linked from the component page.
- YourOrganization alerting on failed applies and prolonged drift.

## UI, CLI and dashboards

- Read-only web UI: run history, plan diff viewer, logs, approve and deny actions.
- CLI or `kubectl` plugin: plan, approve, logs, unlock, rerun; scriptable with JSON output.
- Prometheus metrics: run duration, failure count, drift count, queue depth, approval wait time.
- Datadog and Grafana dashboards and monitors shipped with the chart.
- Structured run logs to Loki and Datadog with labels for stack, team, cluster and commit.

## Auditing

- Immutable record of who approved, which plan hash was applied, from which commit, and when.
- Audit records stored outside the cluster with retention that meets compliance requirements; Kubernetes audit logs and pod logs are not sufficient.
- Plan files and logs stored durably and independent of pod cleanup. (`keepCompletedPods` is not retention)

## Operations and maintenance

- Release discipline: semver, changelog, CRD versioning with conversion webhooks, documented upgrade path.
- Bus factor: more than one maintainer, or a decision that YourOrganization forks and owns the project.
- Runbooks for stuck runs, held locks, failed approvals and controller crash loops, with a clear on-call owner.
- Capacity: pod-per-run overhead at YourOrganization's stack count, PVC sizing and cleanup. (exists: `persistentVolumeSize`, `cleanupDisk`)
- Licensing decision between Terraform (BUSL) and OpenTofu, with operator support for the chosen binary.
- Adoption path from Atlantis: existing state imported with no resource churn, both systems able to run side by side per stack.

## Open questions

- Does the approval flow apply the stored plan file or re-plan after approval?
- Where does audit data live, and who owns its retention?
- Who owns the operator on call: Release Engineering or each consuming team?
