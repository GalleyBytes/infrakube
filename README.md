# Infrakube

Infrakube is a self-hosted infrastructure-as-code management platform for Terraform and OpenTofu. Manage infrastructure through a web dashboard, command line or interactive terminal, with GitOps manifests, scoped access and approval of the exact plan that will run.

The successor to [terraform-operator](https://github.com/galleybytes/terraform-operator), Infrakube brings the API, dashboard, CLI, TUI and execution workers together in one project. Its platform resource is **`platform.infrakube.io/v1alpha1`, `kind: Stack`**. The repository also retains the legacy `Terraform` and `Tofu` controllers; they are separate from the new platform workflow.

## Features

- Web dashboard, `infractl` CLI and interactive `infractl tui` for stacks, plans and run history.
- Terraform and OpenTofu execution in isolated Kubernetes Jobs, using administrator-configured engine versions and approved module releases.
- OIDC sign-in and group-based access scoped by team, namespace, environment and module.
- Saved-plan approval with digest verification, policy checks and configurable separation of duties.
- Global and delegated module safeguards for deletions, replacements, change limits and required tags, with optional OPA evaluation.
- Kubernetes desired-state reconciliation, scheduled drift detection and post-apply verification.
- Encrypted plan and diagnostic artifacts, structured execution events, audit records, backup and recovery controls.

## How it works

1. An administrator publishes reviewed modules and configures identities, destinations and execution permissions.
2. A user declares a Stack with a module release and inputs, through a Kubernetes manifest or the API.
3. Infrakube prepares a plan and evaluates policy. An authorized reviewer approves that saved plan.
4. A worker rechecks authority, policy and plan integrity, applies the approved plan and verifies the result.

The API, dashboard, manifest reconciler and scheduler run in `infrakube-platform`. Workers execute separately in Kubernetes Jobs. The browser, CLI and TUI use the same authenticated API and authorization rules.

## Get started

### Use an existing installation

Open your organization's Infrakube address and sign in. Select a stack to inspect its configuration, plan, logs and history. The installation includes documentation at `/docs`, with Quick start, Installation, a first-change tutorial and separate CLI and TUI guides.

To build the terminal client from this repository:

```sh
go build -o ./bin/infractl ./cmd/infractl
export PATH="$PWD/bin:$PATH"
infractl configure --url https://infra.example.org \
  --issuer https://identity.example.org/realms/company --client-id infrakube
infractl login --open
infractl stacks list
infractl tui
```

Use the platform address, issuer and client ID supplied by your administrator. For private certificate authorities and other client options, see the [client reference](docs/platform-clients.md).

### Declare a stack

A Stack references an administrator-approved catalog entry rather than embedding a worker image or arbitrary execution commands:

```yaml
apiVersion: platform.infrakube.io/v1alpha1
kind: Stack
metadata:
  name: application-cache
  namespace: payments-staging
spec:
  team: payments
  environment: staging
  account: shared-services
  region: us-east-1
  engine: tofu
  module: application-cache
  release: v1.0.0
  inputs:
    size: small
  driftIntervalSeconds: 900
```

Replace the example tenant, destination, module release and inputs with values configured in your installation. Secret inputs use approved namespace-local Secret references. A new or changed manifest prepares a plan; applying infrastructure changes requires approval. Deleting a Stack does not destroy its infrastructure.

### Deploy the platform

Build the service from source:

```sh
go build -o ./bin/infrakube-platform ./cmd/platform
```

Deployment brings together Kubernetes worker namespaces, PostgreSQL, OIDC, TLS, a reviewed module catalog, engine binaries and protected credentials. Start with the [deployment and security reference](docs/platform.md); build definitions are in [`build/platform.Dockerfile`](build/platform.Dockerfile) and [`build/platform-runtime.Dockerfile`](build/platform-runtime.Dockerfile). The Stack schema is in [`deploy/platform/stack-crd.yaml`](deploy/platform/stack-crd.yaml).

## Coming from terraform-operator

The new Stack API is not a renamed Terraform resource. Module selection, engine configuration, credentials, approvals and state ownership are organized differently. Legacy resources in this repository use `infrakube.galleybytes.com/v1` with `kind: Terraform` or `kind: Tofu`; the platform uses `platform.infrakube.io/v1alpha1` with `kind: Stack`.

The legacy controllers and the platform can run alongside each other without automatically adopting each other's resources. Keeping the legacy controllers is not a claim of feature parity in the Stack API. There is no automatic legacy-to-Stack converter or state-adoption workflow today.

A safe migration should preserve existing infrastructure: inventory the old configuration and backend, map it to an approved module, stop the old writer, back up and transfer or adopt state through a verified procedure, and review a plan before enabling new writes. Changing the resource kind or applying a Stack alone does not transfer state ownership. Never let both workflows manage the same infrastructure concurrently.

Release parity must be demonstrated for module sources, engine and provider versions, state backends, credentials, task options and plugins, outputs, approvals, deletion behavior, recovery and migration. These are behavioral acceptance criteria, not a requirement to copy every legacy spec field into the new API.

## Documentation and development

| Topic | Reference |
| --- | --- |
| Platform architecture, deployment and security | [Platform reference](docs/platform.md) |
| CLI, TUI and dashboard contracts | [Client reference](docs/platform-clients.md) |
| Platform tests and real-engine readiness | [Platform testing](docs/platform-testing.md) |
| Legacy controller tests and Kubernetes smoke tests | [Controller testing](docs/testing.md) |
| Architecture diagram | [Portable SVG](docs/platform-architecture.svg) |

The platform readiness suite uses a private PostgreSQL fixture, real Terraform and OpenTofu processes and browser acceptance tests, without provisioning cloud infrastructure or using an existing installation. Kubernetes, provider IAM, backend compatibility, migration and scale acceptance also need representative deployment tests before a release.

## Community

Join the channel: https://discord.gg/J5vRmT2PWg
