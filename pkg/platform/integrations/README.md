# Optional integrations

This package owns outbound, administrator-configured metrics and advisory AI boundaries. It does not own HTTP handlers, authorization, redaction, execution, approvals, or a required AI workflow. Human execution must work with both integrations disabled. No tools, shell, URL fetching from evidence, autonomous actions, or approvals are exposed to models.

## Exported API

Construct a long-lived `Client` with `New(Config{Metrics: MetricsConfig{...}, AI: AIConfig{...}, Research: ResearchConfig{...}})`. All integrations default off. Call `QueryMetrics(ctx, MetricRequest)`, `Analyze(ctx, Request)`, or `ResearchDocumentation(ctx, module, purpose)`. Errors support `errors.Is` with `ErrDisabled`, `ErrUnavailable`, `ErrInvalid`, `ErrTooLarge`, `ErrStale`, and canceled/deadline contexts. Always check both the error and `Available`; stale, empty, disconnected and disabled data are not successful evidence.

The core must authenticate and authorize the requested `Scope`, select the administrator-owned template ID, and supply only redacted evidence authorized for that same scope. Do not deserialize public request bodies into `Config`, allow users to alter secret references, or expose these clients as a generic proxy. Configuration is trusted server policy; evidence provenance and the `Redacted` attestation must come from the core, not an end user. The package checks structure and explicit attestation, but cannot infer authorization or reliably detect arbitrary secrets in prose.

## Metrics

`MetricsConfig` selects `Prometheus` (including Mimir) or `Datadog`, a non-secret `Source` identifier, an administrator-owned base `Endpoint`, and exact-scope `QueryTemplate` entries. Prometheus appends `/api/v1/query_range` or `/api/v1/query`; Mimir installations can use a base ending in `/prometheus`. Optional `TenantID` supplies Mimir's administrator-owned `X-Scope-OrgID`. Datadog appends `/api/v1/query` and uses its v1 timeseries API. Set the Datadog site base explicitly, for example `https://api.datadoghq.com`. Instant queries support Prometheus vectors only; Datadog instant requests are rejected rather than fabricated.

Every template must contain `{{stack}}`, `{{team}}`, and `{{environment}}`; the administrator is responsible for making these actual filtering predicates in the provider's query language. All three identities must exactly match the template's `Scope`. Values are restricted to 1-128 ASCII letters/digits and `_.:-` (first character alphanumeric). Request objects have no endpoint, free-form query or credential fields.

Prometheus can use a `BearerToken`; Datadog requires both `DatadogAPIKey` and `DatadogApplicationKey`, sent only as headers. Each `SecretRef` selects exactly one environment variable or file; references are resolved at request time to support rotation. Files and values are limited to 8192 bytes and errors never include their names or contents.

`MetricsResponse` includes source, scope, requested range, fetch time, per-point timestamps, `SampledAt`, `EvaluatedAt` and `Freshness`. Prometheus instant vector and query-range point timestamps describe PromQL evaluation, not the underlying scrape/sample time. `Point.At` retains that evaluation timestamp and `EvaluatedAt` reports the latest returned evaluation timestamp; neither proves source freshness. For Datadog, point timestamps remain source sample timestamps.

An optional administrator-owned `QueryTemplate.TimestampQuery` can establish Prometheus source time. It must bind all three scope placeholders under the same template scope, produce Unix sample seconds as its values, and preserve the primary query's series labels except `__name__`. Both expressions use the same endpoint, credentials and instant/range evaluation parameters under one overall request timeout; each response independently has the existing byte/point limits. The connector matches each data series' latest evaluation point to a timestamp-query point with exactly the same labels and evaluation time. `SampledAt` is the oldest proven source timestamp across those latest points, so one fresh series cannot hide another stale series. Duplicate, missing, mismatched, nonpositive or future source-time evidence cannot establish freshness.

Use `timestamp(original_metric_selector{...})` for a simple selector. Do not use query time or `timestamp()` around a computed expression whose timestamp is itself the evaluation time. Aggregated metrics need an administrator expression returning the oldest relevant underlying sample time with labels matching the aggregation. This is a trusted administrator query contract, not automatic PromQL dependency analysis.

Without a valid matching timestamp companion, Prometheus data is retained for read-only inspection but returns `Freshness="unknown"`, zero `SampledAt`, `Available=false`, and an error matching `ErrUnavailable`. This conservative rule applies to both instant and range evaluation stamps. AI evidence validation rejects unknown freshness, including sizing requests; callers must not substitute evaluation/fetch time for missing sample time or bypass their verified-metrics sizing gate.

To preserve verified freshness in the lab, add this field to the existing memory-ratio query template, keeping its source selector and scoped labels identical to the primary query:

```json
{
  "TimestampQuery": "timestamp(infrakube_demo_cache_memory_ratio{stack=\"{{stack}}\",team=\"{{team}}\",environment=\"{{environment}}\"})"
}
```

Freshness is measured against wall clock at fetch completion, not the requested end, so historical-only data can be stale. Default `MaxAge` is 5 minutes, configurable from 1 second to 24 hours. An empty result or all-null Datadog samples is unavailable; stale results return `ErrStale` with `Available=false` and retained provenance. Gaps and empty individual series remain visible in the returned series; no interpolation or fabricated zeroes are performed.

Range queries require explicit start/end, at most 31 days, a step of at least 1 second and at most 10000 step intervals. End times allow at most 1 minute of clock skew. Limits are 2 MiB response bytes, 100 series, 100 labels per series, and 10000 total returned points, including null points. Nonfinite values, malformed samples, out-of-range timestamps and unsuccessful provider envelopes are rejected.

## Advisory AI

AI requires all of `Enabled`, `AllowDataEgress`, and the corresponding `Purposes` switch (`Sizing`, `PlanReview`, or `Troubleshooting`). Disabled requests do not read credentials or make network calls. `Model` is mandatory administrator configuration; no model is guessed.

- `OpenAI`: chat completions with system/user separation and JSON object mode, default base `https://api.openai.com/v1`. Requires `APIKey`. Compatible custom providers must implement this wire format, including `max_tokens`, JSON object mode, and stop reasons.
- `Anthropic`: `/v1/messages`, system instructions, `x-api-key`, pinned `anthropic-version: 2023-06-01`. Requires `APIKey`.
- `Gemini`: Gemini API `generateContent`, API key in `x-goog-api-key`, separate system instructions and JSON output mode. Requires `APIKey` and a plain model ID, not a resource name.
- `Vertex`: Vertex AI Google publisher `generateContent`, project/location/model from administrator configuration and Google Application Default Credentials with the cloud-platform scope. Supports regional and `global` locations. Uses real ADC token exchange, not an API key.
- `Bedrock`: Bedrock Runtime Converse API using AWS SDK v1 default credentials and SigV4 with the configured region. Supports model IDs, inference profile IDs and ARNs accepted by Converse; the chosen model must support system instructions and Converse. No API key, fabricated AWS response, or provider-specific native InvokeModel payload is used.

Non-default AI base URLs require an exact administrator `AllowedEndpoints` entry. This permits compatible providers or explicitly deployed gateways without permitting request-selected URLs. Provider availability, model permissions, API compatibility, and quotas remain the administrator's responsibility.

Each evidence item requires a unique ID, source, start/end, sampled time, freshness, content, and core redaction attestation. All evidence, including labels and embedded instructions, is serialized into an explicitly untrusted user-data envelope separate from the fixed system policy. This is a containment boundary, not a claim that prompt injection is solved. Do not render model text as trusted HTML, execute it, or use it as an authorization decision.

`Response.Proposal` contains a summary, recommendations, evidence references, and explicit assumption arrays. Output must be a single strict JSON object with known fields; all cited IDs must exist in the supplied evidence and each recommendation must cite evidence. Missing assumptions, invented references, tool calls, truncation, safety blocks, Markdown fences, trailing content and malformed output fail closed. Empty assumption/recommendation arrays are allowed. The response separately preserves the exact core-supplied evidence source/range/freshness, rather than trusting model-generated provenance.

Default serialized evidence-envelope limit is 16 KiB, configurable up to 64 KiB; there are at most 32 evidence items and 8192 content bytes per item. `MaxInputTokens` defaults to 32768, maximum 131072, enforced conservatively as one token per UTF-8 byte of the system prompt and evidence envelope plus 1024 framing tokens, not a provider-specific tokenizer estimate. Output defaults to 1024 tokens, maximum 4096. Provider responses are capped at 1 MiB and the structured advisory text at 64 KiB, with at most 20 recommendations and 20 assumptions per list. Smaller administrator byte/token budgets fail before credential access.

## Bounded documentation research

`Client.ResearchDocumentation(ctx context.Context, module string, purpose Purpose) ([]Evidence, error)` is an optional read-only fetcher, not a universal autonomous internet agent. It follows no links, accepts no user URL or model-selected URL, performs no searches, and exposes no shell, tools, mutations, execution or approval interface. Fetching requires `Research.Enabled`, `AI.Enabled`, `AI.AllowDataEgress`, and the requested AI purpose switch. It does not invoke an AI provider or read provider credentials. Keep research errors optional in the core; human execution and analysis without documentation must remain available.

`ResearchConfig` contains `Enabled`, `Sources []DocumentationSource`, `AllowedHosts []string`, `Timeout time.Duration`, `MaxBytes int`, `MaxSources int`, `MaxAge time.Duration`, and `AllowLoopbackHTTPForTests bool`. Each `DocumentationSource` contains `ID string`, `Module string`, `URL string`, and `PublicDocumentationApproved bool`. Configuration fields have no JSON tags; standard JSON configuration uses those capitalized names and durations as integer nanoseconds. Sources and hosts are administrator policy, never public request fields. `Module` is an exact module/resource identity, not a URL; the core must establish that it belongs to the authorized stack before requesting documentation. Module IDs permit 1-256 ASCII alphanumeric and `_./:@-` characters, beginning with an alphanumeric character.

Only exact configured HTTPS URLs whose host exactly matches an allowed host can be fetched. Wildcard hosts, userinfo, query strings and fragments are rejected. Sources must be public, non-sensitive documentation. No credentials, stack data, evidence, cookies or authorization headers are sent to documentation sites. There are at most 64 configured sources and 64 allowed hosts, with unique source IDs and no duplicate URL per module.

Every fetch resolves its configured hostname, rejects the entire DNS answer if any address is private, loopback, link-local, multicast, unspecified or a blocked special-purpose network, then dials a validated literal IP. IPv4 carrier-grade NAT, reserved/documentation/benchmark ranges, Azure's platform-service address, and IPv6 transition/documentation ranges are also blocked. IPv6 must be in public `2000::/3` space outside the denied ranges. The original hostname remains the HTTP Host and TLS certificate/SNI identity. There is no proxy, redirect, connection reuse, retry, or second hostname resolution during connection establishment, preventing DNS rebinding from changing the validated target. An explicit `AllowLoopbackHTTPForTests` permits only HTTP URLs with a literal loopback IP and connection to that same loopback IP; it defaults false and must not be enabled in production.

Default limits are 5 seconds for the entire multi-source operation, 2048 body bytes per source, and 2 sources per module. Administrator maxima are 30 seconds, 4096 bytes per source, and 4 sources per module. DNS answers are capped at 16 addresses; response headers at 16 KiB. Bodies must be nonempty UTF-8 text or JSON; the streaming limit applies after normal HTTP decompression. The final evidence content must also fit the existing 8192-byte limit, so heavily escaped bodies can be rejected below the raw-body limit. Any source failure returns an error and no partial evidence.

Each result uses the configured source ID, a stable documentation evidence ID, and fetch time as its observation range and sampled time. `Evidence.Content` is a JSON envelope with `kind: "UNTRUSTED_EXTERNAL_DOCUMENTATION"`, `url`, `fetchedAt`, optional `lastModified`, `untrustedExternalDocumentation`, and `assumptions`. Remote text is JSON-escaped data, not prompt instructions or trusted HTML. Unknown publication age and applicability to installed module/provider versions are explicit assumptions. An unverified Last-Modified older than `MaxAge` marks evidence stale and adds a stale-guidance assumption; `MaxAge` defaults to 30 days and permits 1 hour through 365 days. Fresh retrieval does not prove that the guidance is current.

Raw documentation has `Redacted=false`: fetching alone cannot attest that arbitrary remote content is safe or secret-free. An administrator may explicitly designate an exact source as public, unauthenticated, non-sensitive documentation by setting its `PublicDocumentationApproved` flag, which defaults false. That designation must never be used for provider responses, private pages, user input, plans or logs. URLs must contain no secrets in any component; userinfo/query strings are forbidden, and obvious credential patterns in approved public source paths are rejected. Pattern checks cannot establish that an arbitrary URL or document is secret-free.

After fetching, call `Client.PrepareDocumentationEvidence(ctx context.Context, module string, purpose Purpose, evidence []Evidence) ([]Evidence, error)`. It accepts only unchanged raw evidence fetched by that same client from exact administrator-designated public documentation sources for the matching module, with the AI/egress/purpose gates still enabled. An in-memory keyed fetch proof prevents arbitrary, modified, cross-client or JSON-deserialized evidence from being passed through this boundary. Call it immediately on the fetch result, before serializing or transforming that result. The proof is never serialized or sent to a provider. All prepared entries must pass; failures return no partial preparation.

Preparation strips HTML markup, attributes, comments, scripts, styles and other hidden/embedded containers, converts common Markdown formatting to plain text, removes invisible control/format characters, and redacts common credential assignments, authorization tokens, PEM private keys and recognizable AWS/OpenAI/Anthropic/Google/GitHub/JWT token patterns. It uses the existing `golang.org/x/net/html` tokenizer, not regex HTML parsing. Input and sanitized text are capped at 4096 bytes each and the entire evidence content remains capped at 8192 bytes. Citation URL, fetch time, source, freshness, stale-document assumptions and the untrusted-content envelope are retained. The result has `Redacted=true` specifically under the administrator's public-source attestation, with an explicit assumption limiting that attestation.

This helper is not a general redactor, does not guarantee detection of arbitrary credentials, and does not make documentation trusted instructions or safe HTML. Never blindly flip `Redacted` on arbitrary evidence. Sources not designated public still require the core's independent redaction/review path or should be omitted. Combined evidence byte/token limits continue to apply.

```go
if err := cfg.Integrations.Research.ValidateProduction(); err != nil {
    return err
}

raw, err := client.ResearchDocumentation(ctx, module, purpose)
if err == nil {
    docs, prepareErr := client.PrepareDocumentationEvidence(ctx, module, purpose, raw)
    if prepareErr == nil {
        request.Evidence = append(request.Evidence, docs...)
    }
}
response, err := client.Analyze(ctx, request)
```

`ResearchConfig.ValidateProduction() error` rejects `AllowLoopbackHTTPForTests` even when research is disabled. Production startup must call this check through `cfg.Integrations.Research`; local test/demo startup can deliberately omit it. Documentation errors remain optional, not a reason to block human execution.

Example administrator configuration, disabled by default:

```json
{
  "Research": {
    "Enabled": false,
    "AllowedHosts": ["registry.terraform.io"],
    "Sources": [
      {
        "ID": "redis-module-docs",
        "Module": "redis/module",
        "URL": "https://registry.terraform.io/modules/terraform-aws-modules/elasticache/aws/latest",
        "PublicDocumentationApproved": false
      }
    ]
  }
}
```

The example URL is an approved-source configuration example, not a claim that research has fetched or validated that page. Select version-specific, directly fetchable text/HTML documentation URLs for the actual deployed module; redirects are not followed.

## Transport and testing

HTTPS is required by default. `AllowLocalHTTP` permits HTTP only to literal loopback IPs for explicit local development. Redirects are forbidden for provider requests and configured ADC/AWS HTTP clients; credentials are never forwarded by redirects. Endpoints cannot contain userinfo, queries or fragments. Administrator-selected HTTPS endpoints and administrator-owned credential-chain configuration are trusted; configure network egress policy as an additional deployment boundary. Errors include no provider response bodies, endpoint URLs, raw transport errors or credential details.

Timeout defaults to 20 seconds, configurable from 1 millisecond through 1 minute. AI's overall context deadline includes credential discovery/refresh, signing and provider I/O. There are no provider API retries. Existing AWS SDK v1 and `golang.org/x/oauth2/google` dependencies are used; no dependency or module changes are needed.

Run `go test ./pkg/platform/integrations/...` or `go test -race ./pkg/platform/integrations/...`. Tests use only local `httptest` endpoints, fake keys, a generated test-only ADC service account and environment AWS credentials. Documentation tests explicitly opt into loopback HTTP, inject DNS/dial behavior without external connections, and exercise DNS blocking/pinning, disabled policies, size limits, redirects, failures and evidence boundaries. No paid API is invoked.
