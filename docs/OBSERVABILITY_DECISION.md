# SunoFlow Observability Decision

**Decision:** SunoFlow will use a hybrid observability model:

- **PostHog** remains the product intelligence and behavioral analytics platform.
- **Sentry** will be used for engineering reliability, application errors, crashes, and diagnostics.

These tools are complementary rather than replacements for one another.

## Rationale

PostHog answers product questions such as:

- Which features are being adopted?
- Where do users abandon dictation, Answer, Try-on, or Control workflows?
- What percentage of workflows complete successfully?
- How do failures affect activation, retention, and user experience?

Sentry answers engineering questions such as:

- What technically failed?
- Where did the failure occur?
- Is a release introducing regressions?
- Can the issue be diagnosed from a stack trace, crash report, breadcrumb, or performance trace?

Using Sentry alone would weaken SunoFlow's product analytics and workflow measurement. Using PostHog alone would weaken native crash investigation, exception diagnostics, and release health monitoring.

## Division of responsibility

| Concern | Primary system |
|---|---|
| Feature adoption and usage | PostHog |
| Funnels and conversion | PostHog |
| Feature flags and experiments | PostHog |
| Dictation, cleanup, Answer, Try-on, and Control workflow analytics | PostHog |
| User-impact measurement | PostHog |
| Expected product-level failure outcomes | PostHog |
| Swift/macOS crashes | Sentry |
| Python sidecar uncaught exceptions | Sentry |
| Go gateway panics and unexpected server exceptions | Sentry |
| Stack traces and crash grouping | Sentry |
| Release regressions and release health | Sentry |
| Performance and distributed tracing, if needed | Sentry |
| Engineering diagnostics for actionable failures | Sentry |

## Failure classification

Not every unsuccessful user outcome is an application exception. The telemetry policy distinguishes expected product outcomes from unexpected technical failures.

### Send to PostHog

Use PostHog for expected or user-visible outcomes, including:

- Cleanup timing out and falling back to raw text
- A user cancelling Try-on
- Screen Recording permission being denied
- Answer returning no usable result
- A user abandoning a workflow
- Network unavailability
- Rate limiting
- Feature unavailability caused by entitlement state

### Send to Sentry

Use Sentry for unexpected or actionable engineering failures, including:

- Swift application crashes
- Python sidecar uncaught exceptions
- Go panics
- Unexpected decoding failures
- Invariant violations
- Repeated gateway 5xx failures
- Sidecar process crashes
- Serious integration failures
- Performance regressions that require investigation

Expected outcomes should not be reported as Sentry exceptions merely because they are unsuccessful. This keeps Sentry actionable while ensuring PostHog reflects the actual user experience.

## Shared correlation metadata

Where appropriate, both systems should use consistent, non-sensitive metadata:

```text
app_version
sidecar_version
gateway_version
platform
feature
workflow_id
environment
```

Feature names should remain consistent across telemetry:

```text
dictation
cleanup
answer
tryon
control
stt
```

A small shared outcome taxonomy should be used for product events:

```text
success
user_cancelled
permission_denied
network_failure
timeout
rate_limited
service_unavailable
unexpected_error
crash
```

Raw transcripts, screenshots, and other sensitive user content must not be sent to either system by default. Such data requires an explicit product and privacy decision, along with user consent where applicable.

## Adoption plan

### Phase 1: Add Sentry selectively

Start with Sentry coverage for:

1. Swift/macOS crashes
2. Python sidecar uncaught exceptions
3. Go gateway panics and unexpected 5xx failures
4. Release health and regression tracking

Continue using PostHog for existing product analytics.

### Phase 2: Standardize correlation

Align app, sidecar, and gateway versions, feature names, workflow identifiers, platform information, and environment metadata across both systems.

### Phase 3: Improve failure classification

Classify events as expected outcomes, user actions, service failures, or unexpected engineering errors before deciding which system receives them.

### Phase 4: Reassess with real usage

After sufficient production usage, review:

- Whether Sentry alerts are actionable
- Whether native crashes require deeper symbolication
- Whether PostHog events support product decisions
- Whether either system produces excessive cost or noise
- Whether duplicate or correlated events are causing confusion

## Final policy

> **If the question is “what did the user experience?”, use PostHog. If the question is “what broke technically?”, use Sentry.**

SunoFlow will not replace PostHog with Sentry. Sentry will be introduced as the engineering reliability layer while PostHog continues to measure product behavior and user impact.
