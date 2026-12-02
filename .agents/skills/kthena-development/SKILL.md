---
name: kthena-development
description: Implement and review Kthena features, bug fixes, Kubernetes APIs, controllers, and router changes. Use when developing Kthena code, adding unit or E2E tests, updating related documentation, or organizing implementation, E2E, and documentation into separate commits.
license: Apache-2.0
---

# Kthena Development

## Read project guidance first

Run commands from the repository root. Read [AGENTS.md](../../../AGENTS.md), [CONTRIBUTING.md](../../../CONTRIBUTING.md), and any instructions or `OWNERS` files applicable to the changed area. Follow their contribution and AI-use policies; this skill supplements rather than replaces them.

Inspect the affected implementation, tests, and nearby patterns before editing. Keep changes focused and preserve compatibility for CRDs, HTTP APIs, and CLI flags. Discuss major design changes before implementing them.

## Go implementation and field documentation

- Follow [Go Code Review Comments](https://go.dev/wiki/CodeReviewComments) and existing package conventions. Keep entrypoints thin and business logic in `pkg/`.
- Keep functions focused, prefer early returns, and define small interfaces at the consumer. Reuse existing helpers instead of adding duplicate abstractions.
- Handle errors explicitly. Add actionable context and use `%w` when wrapping errors so callers can inspect their causes.
- Pass `context.Context` as the first parameter for cancellable operations and propagate cancellation and deadlines. Bound retries, close owned resources, and avoid goroutine leaks or unsynchronized shared state.
- For each newly defined struct, document its purpose and add field comments explaining important fields, including unexported fields. Explain meaning rather than repeating the field name. Include units, valid ranges, zero/nil semantics, defaults, ownership, or concurrency rules when relevant.
- Document fields that influence routing, scheduling, reconciliation, lifecycle, or external API behavior. Keep comments consistent with validation and runtime behavior; update them when semantics change. Avoid boilerplate comments for obvious fields or trivial test-case containers.
- Format changed Go files with `gofmt` and follow existing import grouping and logging conventions.

## Kubernetes community requirements

Follow the [Kubernetes API conventions](https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md) and existing client-go/controller-runtime patterns.

- Design reconciliation to be idempotent and safe under retries, concurrent changes, deletion, and partial failures. Use workqueue retry/backoff behavior rather than tight polling loops.
- Use informer/lister or controller-runtime caches as appropriate. Never mutate cached objects directly; take a `DeepCopy` before modification.
- Use owner references and finalizers correctly. Make finalizer cleanup retry-safe, and do not leave resources permanently terminating on recoverable failures.
- Keep user intent in `spec` and observed state in `status`. Use the status subresource, meaningful conditions, observed generation where applicable, and events for actionable lifecycle changes. Handle update conflicts without overwriting unrelated changes.
- Preserve API compatibility. Define field validation, defaulting, optionality, and list/map semantics consistently with nearby APIs. Keep field comments, kubebuilder markers, CRDs, deepcopy code, and generated clients synchronized.
- Run `make generate` after API/codegen changes; never hand-edit generated files. Inspect its output, including generated documentation and module-file changes.
- Use least-privilege RBAC and existing structured logging conventions. Do not expose credentials or sensitive request data in logs, examples, or fixtures.
- For ModelServing changes, check rollout, scaling, revision, and recovery behavior against the relevant Deployment/StatefulSet semantics. Explain intentional differences in the design or documentation.
- For router changes, check concurrency safety, backend readiness, cancellation, timeouts, retry behavior, observability, and hot-path allocations.

## Unit tests: prefer table-driven cases and testify

Add or update unit tests for every changed behavior. A bug fix should include a regression case that fails without the fix.

- Prefer table-driven tests with named cases and `t.Run`. Store inputs, expected results, and expected errors explicitly in the case table.
- Cover normal behavior, meaningful boundaries and zero/nil values, invalid input, and relevant dependency failures. Test observable behavior rather than mirroring implementation details.
- Use `github.com/stretchr/testify/assert` for result comparisons and independent checks, such as `assert.Equal(t, want, got)`, `assert.Empty`, `assert.Len`, `assert.ErrorIs`, or `assert.ErrorContains`. Reuse the existing dependency.
- Use `github.com/stretchr/testify/require` for prerequisites when continuing would be unsafe or misleading, such as setup errors or a nil result before dereferencing it. Then use `assert` for the resulting values.
- Prefer semantic assertions: use `assert.ElementsMatch` only when order is irrelevant, `assert.InDelta` for justified numeric tolerances, and error identity/type checks instead of brittle full error-string comparisons.
- Create isolated fixtures for each case and register cleanup with `t.Cleanup`. Use `t.Parallel` only when cases do not share mutable state or external resources. Do not use fatal `require` assertions from helper goroutines.
- A standalone test is appropriate when a scenario has a distinct lifecycle or a table would obscure its intent. Do not force unrelated workflows into a table, and do not rewrite unrelated tests merely to change their style.

## E2E tests

Read [test/e2e/README.md](../../../test/e2e/README.md). Extend the existing suite for the affected category and reuse `test/e2e/framework/`, `test/e2e/utils/`, and the Helm-based setup instead of creating a separate installation path.

- Exercise user-visible behavior through real APIs and components. Assert the resulting state or routing decision, not just successful resource creation.
- Use bounded condition-based waits instead of arbitrary sleeps. Make failures diagnosable with relevant logs, events, and object status.
- Do not weaken assertions, skip failing scenarios, or inflate timeouts to hide regressions. Use deterministic fixtures and avoid live external credentials.
- Clean up resources owned by the tests, including after failures. On a shared host, use an isolated cluster name and matching cleanup configuration; never remove someone else's cluster. Delete a test cluster when it is no longer needed.

## Documentation

Update the relevant source under `docs/kthena/docs/` when behavior or public configuration changes. Update examples and Helm documentation as appropriate. Explain important defaults, compatibility implications, limitations, and intentional deviations from Kubernetes behavior.

Reuse existing architecture and development documentation instead of copying large sections into this skill. Generate reference documentation through the repository tooling rather than editing generated content by hand.

## Separate implementation, E2E, and documentation commits

When commits are requested, keep these categories in separate commits:

1. **Implementation and unit tests**: production code, focused unit tests, required dependencies, and runtime/generated artifacts such as CRDs, deepcopy code, generated clients, and required chart changes.
2. **E2E tests**: E2E scenarios, fixtures, and supporting test harness or CI changes needed for those scenarios.
3. **Documentation**: human-facing documentation, generated reference docs, and documentation examples. A README explaining an E2E suite belongs here too.

Keep unit tests with their implementation so the implementation commit is independently testable. Do not mix E2E tests or standalone documentation changes into it. Inline Go comments and API generation markers stay with the code they describe; they are not a separate documentation commit.

Run generators normally, then group their output by purpose: runtime artifacts with implementation, generated reference documentation with documentation. Keep generation reproducible across the completed series. Use multiple focused commits within a category when useful, but do not create empty commits for unaffected categories.

Inspect the staged diff and use explicit paths or hunks rather than staging the whole worktree blindly. Do not include unrelated or pre-existing user changes. Do not squash these categories together unless explicitly requested. Do not create commits or rewrite history without authorization. Follow the repository's human-authorship requirements for commit messages and AI disclosure.

## Verification and handoff

Start with focused tests for the changed packages and behavior. Add `-race` for concurrency-sensitive changes. Before submitting code changes, follow the repository's required checks:

| Change | Verification |
| --- | --- |
| Go code | `make lint`, `make test`, and `make build` |
| API or generated artifacts | `make generate`; `make gen-check` on the completed, clean commit series |
| Controller E2E | `make test-e2e-controller-manager` |
| Router E2E | `make test-e2e-router` |
| Gateway API E2E | `make test-e2e-gateway-api` |
| Gateway inference extension E2E | `make test-e2e-gateway-inference-extension` |
| Published documentation | `make test-docs` |

`make test` also runs generation. Inspect resulting changes before grouping commits. `make gen-check` uses `git diff --exit-code`, so unrelated uncommitted changes can cause failure; do not discard them to make the check pass.

Run only the relevant E2E categories, preserve their exit status, and use `make test-e2e-cleanup` with the same `CLUSTER_NAME` used for setup. Respect host resource limits when building or creating clusters.

For skill-only edits outside the published documentation, check skill metadata, links, and the diff; a Go build or cluster is unnecessary. In the final handoff, report what changed, which checks actually ran, and any failures or unverified behavior. Never claim an unexecuted check passed.
