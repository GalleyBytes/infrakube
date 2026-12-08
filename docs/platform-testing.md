# Platform testing guide

The readiness suite exercises the platform without provisioning cloud infrastructure or using an existing installation. One Python runner orchestrates Go unit/integration tests, a private PostgreSQL instance, actual Terraform and OpenTofu binaries, and Chromium dashboard tests. The same runner works locally and in GitHub Actions. This is a regression gate, not a claim of complete production certification.

## Run it and watch the logs

From the repository root:

```sh
python3 hack/platform-readiness.py --download-engines
```

The terminal shows each phase as it starts and finishes, selected engine versions, every real-engine scenario, package results and a test-count summary. Output is flushed immediately rather than withheld until the suite finishes. To print every Go test and subtest, add `--verbose`:

```sh
python3 hack/platform-readiness.py --download-engines --verbose
```

Every Go test start/result is written to the log regardless of console verbosity. In another terminal, watch it or search the completed run:

```sh
tail -f .local/platform-readiness/readiness.log
grep 'TEST FAIL' .local/platform-readiness/readiness.log
grep 'TestRealEngineReadiness/tofu/' .local/platform-readiness/readiness.log
```

The latest run replaces the previous `readiness.log`, `report.json` and `junit.xml`. Use a separate output directory to retain a run:

```sh
python3 hack/platform-readiness.py --download-engines --output-dir .local/platform-readiness/release-check
```

| Output | What it contains |
| --- | --- |
| `readiness.log` | UTC timestamps, phase descriptions, tool versions, every Go test start/outcome/duration, package results and bounded failure diagnostics. Read this first. |
| `report.json` | Structured phase/test outcomes, versions, durations, failure details and `test_counts`. Leaf cases exclude parent grouping entries, so totals do not double-count nested tests. |
| `junit.xml` | The same phase/test outcomes in a format CI test-report viewers understand; includes parent entries. |

These are projected test-progress logs, not a dump of Terraform stdout, raw Go JSON, plan/state contents, database records or credentials. Failed Go assertions retain bounded source-located diagnostics with structured/private payloads omitted. Files are mode 0600; generated database credentials/URLs are redacted. A logging failure makes the run fail rather than silently reporting successful evidence.

## What happens during a run

| Phase | Work performed |
| --- | --- |
| Setup | Locate Go, Node, PostgreSQL and both engines; validate versions. Download missing engines only with `--download-engines`, using pinned official archives and verified SHA-256 checksums. Existing supported installations take precedence; the log records the actual versions. |
| PostgreSQL | Initialize a new SCRAM-authenticated database cluster and empty database on a random loopback port, using generated credentials. Nothing connects to your existing lab database. |
| Go vet | Statically check the platform packages and both command entry points. |
| Go tests | Run the standard Go test framework with the race detector and caching disabled. Tests create disposable schemas, namespace-scoped non-owner worker roles and generated fixture keys. Include database-backed transactions/RLS tests and the real-engine scenarios below. |
| JavaScript syntax | Check the dashboard application script with Node. |
| Chromium | Run `test/e2e/platform-navigation.mjs` against deterministic HTTP/API fixtures, checking dashboard behavior and browser execution rather than a live enterprise identity provider. |
| Cleanup | Stop only the database created for this run and delete its owned private workspace. Keep the log, reports and downloaded tool cache. Cleanup failures fail the gate. |

The real-engine fixture starts an actual HTTP API and a test OIDC issuer with signed tokens. Requests go through the real signature/audience/expiry and group authorization checks. Executors connect using real namespace-restricted PostgreSQL roles and launch actual engine processes. Native execution uses the built-in `terraform_data` resource, so create/update/delete/replacement are real engine operations on local state without third-party providers, cloud accounts or billing. Worker scheduling is orchestrated synchronously by the test harness, not by real Kubernetes Jobs.

The child environment excludes inherited cloud/Kubernetes/engine credentials and redirects HOME, temporary files and configuration directories into the fixture. The suite does not load `.local/platform/credentials.json`, change lab Stack manifests or deploy anything to Kubernetes. Tool downloads and Go build/module caches can use the network; infrastructure scenarios make no cloud API calls.

## Real-engine scenarios

Every scenario runs separately for Terraform and OpenTofu, with its own API/database/identity fixture. Log names follow `TestRealEngineReadiness/ENGINE/SCENARIO`; nested names identify role or revocation cases.

| Scenario shown in the log | What a passing result establishes |
| --- | --- |
| `create-update-noop-and-drift` | An independently approved, digest-bound saved plan creates and updates local resources; no-op plans preserve inventory; public evidence is redacted; completed applies cannot replay; drift checks never apply or mutate native state. |
| `signed-identities-and-permission-matrix` | Viewer, operator, reviewer, scoped/global administrator, module owner/editor and outsider identities have the intended access. Invalid/expired/wrong-audience tokens, lookalike groups, cross-tenant access and worker database privilege escalation are rejected. |
| `independent-and-scoped-self-approval` | Separation of duties is the default. Scoped exceptions and administrator self-approval work without granting an approval role to an otherwise unauthorized user. |
| `delegated-module-policy-and-global-boundary` | Module editors cannot promote themselves; module policy can deny changes, but cannot bypass global change limits, required tags or module/engine allowlists. |
| `module-revision-isolation-and-conflicts` | Stale settings writes conflict. Editing one module invalidates that module's approval without invalidating another module's approval. |
| `concurrent-approval-and-explicit-denial` | Two simultaneous reviewers produce exactly one atomic approval. An explicit rejection is terminal, cannot later be approved and does not change native state. |
| `deletion-and-replacement-safeguards` | Native deletion/replacement is denied by default and by either restrictive policy. It succeeds only when both global and module policies permit it. Metadata deletion and a destroy request cannot bypass the gate. |
| `approval-revocation-before-apply` | Policy, delegation, approver-role, source, secret-version and approval-expiry changes stop previously approved work before native apply. |
| `artifact-tampering-blocks-apply` | Authenticated saved-plan corruption prevents apply. |
| `invalid-input-and-safe-retry` | A real engine validation failure is safely classified; corrected inputs require and successfully execute a fresh plan. |
| `native-state-backup-restore-and-recovery` | Encrypted native state round-trips correctly; corruption and overwriting a restore destination are rejected; attested read-only recovery recognizes a completed native apply without replaying it. |
| `request-rate-enforcement` | An authenticated identity exhausts its request budget, receives HTTP 429 and can resume after refill. |

Other Go tests cover configuration validation, authorization/policy/OPA behavior, saved-plan and audit transactions, encryption, backup safety, scheduler/Job specifications, CLI/TUI behavior and dashboard logic. The Chromium suite covers navigation/history, paging, current versus historical views, exact-plan confirmation, module/global administration forms, permission-dependent controls, conflicts and mobile layout. Package/test names for all of them are in `readiness.log`; machine-readable details are in `report.json`.

The terminal also has a standalone, standard-library Python acceptance suite for macOS/Linux. It builds no infrastructure and uses no installation credentials: the actual client runs inside pseudo-terminals against a private loopback HTTP fixture with a generated bearer token. It checks fleet pagination, live search, modules/source, mnemonic tabs and underlined hotkeys, continuous borders, resource/log navigation, read-only history, cancellation versus exact-plan confirmation, resizing, guarded quitting with `:q` then Enter or consecutive Ctrl-C, and prompt terminal restoration while API requests are blocked. Run it after building the client:

```sh
go build -o ./bin/infractl ./cmd/infractl
python3 test/e2e/platform-tui.py --binary ./bin/infractl
```

The GitHub Actions workflow runs this separately in **Terminal workspace acceptance**, with its verbose results in that step's log. Go model tests cover stale responses, changed/revoked capabilities, pasted hotkeys, token/control-character redaction and bounded rendering at small and wide terminal sizes.

Terminal sign-in acceptance uses an isolated fixture OIDC provider and checks missing credentials, expired token files, expired environment credentials, expiration during an active session, public device instructions, S256 PKCE polling, cancellation, guarded exit and credential reuse after restarting the binary. Separate Go tests verify platform rejection before persistence, stale-login response rejection, protected atomic token replacement and token-directory/symlink safeguards. These fixtures do not certify an enterprise identity provider; they exercise the real client flow without using installation credentials.

## Requirements and failure handling

Prerequisites are Python 3.9+, Go with race-detector support, Node, native PostgreSQL tools (`initdb`, `pg_ctl`, `psql`) and Playwright Chromium. If PostgreSQL is not discoverable, pass `--postgres-bin /path/to/postgresql/bin`. Engine overrides are `--terraform /path/to/terraform` and `--tofu /path/to/tofu`. Browser setup, if missing:

```sh
npm ci --prefix test/e2e/platform
cd test/e2e/platform
npx --no-install playwright install chromium
```

A missing dependency, failed phase, missing/empty/skipped real-engine subtree, unfinished Go test, failed cleanup or unavailable log/report publication returns a nonzero exit status. The remaining phases are not presented as passed. The log still records cleanup and the available failure information. Abrupt termination that the process cannot handle, such as SIGKILL or host loss, cannot guarantee cleanup or a completed report.

Run the runner's own lifecycle, result-parser, logging, redaction, download-integrity and cleanup tests separately:

```sh
python3 -m unittest discover -v -s hack -p test_platform_readiness.py
```

## GitHub Actions and separate staging tests

`.github/workflows/platform-readiness.yaml` prepares an Ubuntu runner, tests the Python runner, installs browser dependencies and runs the same readiness command. Relevant pull requests trigger it; manual dispatch is also declared. In an executed workflow, open the **Release readiness** step for live progress, then download the **platform-readiness** artifact for `readiness.log`, `report.json` and `junit.xml`, including failed-run evidence where publication succeeds. The workflow needs read-only repository permissions and no cloud or lab secrets. It must first be committed/pushed before it can run on GitHub; manual dispatch requires the workflow on the default branch.

This gate does not validate real Kubernetes Job admission, network policies, live workload identity/cloud IAM, cloud provider behavior, a real enterprise IdP, interrupted remote writers, HA/failover or production load. `test/e2e/platform-browser.mjs` is a separate read-only live identity/dashboard acceptance test. `test/e2e/platform-lifecycle.py` is a separate mutable lab lifecycle test requiring an explicitly prepared environment; do not treat it as part of this isolated gate or run it against an arbitrary cluster.
