# Contributing to Kthena

Thank you for your interest in improving Kthena! This guide outlines how to get started, the workflow we follow, and the expectations for contributors. The structure closely follows the [Volcano](https://github.com/volcano-sh/volcano/blob/master/contribute.md) contributor guide, with adjustments for the Kthena project.

## 👋 How to Get Involved

* Join the conversation on GitHub:
  * [Issues](https://github.com/volcano-sh/kthena/issues) for bug reports and feature requests
  * [Discussions](https://github.com/volcano-sh/kthena/discussions) for design questions and ideas
* Chat with maintainers via Slack (link in the project README)
* Review the [code of conduct](https://github.com/volcano-sh/community/blob/master/code_of_conduct.md) before participating

##  Contribution Workflow

### 1. Pick or Propose Work

* Search open issues labeled `good first issue` or `help wanted`
* If you have a new idea, open an issue describing the motivation, proposal, and alternatives
* For large changes, propose an enhancement in Discussions first to get feedback

### 2. Set Up Your Environment

* Install Go (version listed in `go.mod`)
* Clone the repository and ensure scripts in `Makefile` run locally:
  * `make lint`
  * `make test`
  * `make build`

### 3. Create a Working Branch

```bash
# from the repo root
git checkout main
git pull origin main
git checkout -b feat/<short-description>
```

### 4. Develop with Tests

* Follow Go best practices and respect existing module structure under `pkg/` and `cmd/`
* Maintain backwards compatibility for user-facing APIs (CRDs, CLI, HTTP schemas)
* Add unit tests in the relevant `*_test.go` files or integration tests under `test/`
* Run `make lint`, `make test`, and `make build` before submitting code changes; follow the additional checks below for API, E2E, or documentation changes

### 5. Commit Conventions

* Use clear, descriptive commit messages: `component: summary`
* Reference issues with `Fixes #<issue-number>` or `Refs #<issue-number>` when applicable
* Sign off your commits if required by your employer/company policies
* Keep core implementation, unit tests, CRD manifests, generated Go code, Helm chart changes, E2E tests, and documentation in separate commits; do not combine these categories unless explicitly requested by maintainers
* Keep hand-written API definitions, inline code comments, and API generation markers with the core implementation. Put generated CRD schemas and their distributed copies in a separate CRD commit, even when stored under chart directories; put generated clients, informers, listers, and deepcopy code in generated-code commits, and chart templates, values, and other deployment configuration changes in chart commits
* Put E2E scenarios, fixtures, and their supporting harness or CI changes in E2E commits; put human-facing documentation, generated reference docs, and documentation examples in documentation commits
* Run generators normally, then group their output by purpose. Keep related implementation, generated-artifact, and unit-test commits adjacent and ordered by dependency. Preserve buildable intermediate commits where possible, and verify the completed series contains all required tests and reproducible generated artifacts; do not create empty commits for unaffected categories
* Inspect generated changes and review hand-written API definitions and chart behavior substantively; separating commits does not remove their review requirements

### 6. Keep Your Branch Up to Date

* Rebase frequently on `main` to reduce merge conflicts:

```bash
git fetch origin
git rebase origin/main
```

* Resolve conflicts locally and rerun tests after rebasing

### 7. Open a Pull Request

* Push your branch and create a PR against `main`
* Fill in the PR template, covering:
  * Problem statement
  * Summary of changes
  * Testing performed
  * Screenshots/logs if relevant
* Link related issues or discussions for context
* Request review from maintainers or area owners (see the `OWNERS` directories)

### 8. Code Review

To make it easier for your PR to receive reviews, consider the reviewers will need you to:

* follow [good coding guidelines](https://go.dev/wiki/CodeReviewComments).
* write [good commit messages](https://chris.beams.io/posts/git-commit/).
* break large changes into a logical series of smaller patches which individually make easily understandable changes, and in aggregate solve a broader issue.
* label PRs with appropriate reviewers: to do this read the messages the bot sends you to guide you through the PR process.

### 9. Address Review Feedback

* Be responsive to comments and iterate quickly
* Reply to each comment once addressed
* Squash commits if asked by reviewers to keep history clean

### 10. Celebrate the Merge 

* Once the PR is approved and checks are green, the maintainer will merge it
* Your contribution becomes part of the Kthena history!

##  Coding Standards

* Follow Go `gofmt` formatting automatically (run `go fmt ./...`)
* Keep functions focused, propagate `context.Context` for cancellable operations, and handle errors with actionable context, using `%w` when wrapping errors
* For newly defined structs, document their purpose and explain important fields, including unexported fields. Include units, defaults, zero/nil semantics, valid ranges, ownership, or concurrency rules where relevant; avoid comments that merely repeat field names
* Maintain consistent log semantics via the shared logging packages under `pkg/`
* Keep public API changes backward compatible; update CRDs and generated clients when fields change (`make generate`)
* Follow the [Kubernetes API conventions](https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md) for field naming, validation, defaulting, and spec/status separation; keep API comments, generation markers, and generated artifacts synchronized
* Keep reconciliation idempotent and safe under retries, conflicts, deletion, and partial failures. Never mutate cached objects directly; take a `DeepCopy` first
* Use owner references, retry-safe finalizers, status subresources, conditions, and events appropriately; keep RBAC permissions minimal
* Document new features under `docs/` and update READMEs/examples when behavior changes

##  AI Guidance

Repository-wide coding-agent guidance lives in [AGENTS.md](./AGENTS.md). The [Kthena development skill](./.agents/skills/kthena-development/SKILL.md) provides task-specific implementation, testing, documentation, and commit-organization workflows. These instructions supplement this contributor guide and do not override the policies below.

Using AI tools to help write your PR is acceptable, but as the author, you are responsible for understanding every change. If you used AI tools in preparing your PR, you must disclose this in the description of your PR. For example, including "This PR was written in part with the assistance of generative AI," in the PR description is sufficient.

Listing AI tooling as a co-author, co-signing commits using an AI tool, or using the `assisted-by`, `co-developed` or similar commit trailer is not allowed.

All contributions must follow the [contributions policies](https://github.com/kubernetes/community/blob/main/contributors/guide/contributing.md) and use [commit messages](https://github.com/kubernetes/community/blob/main/contributors/guide/pull-requests.md#commit-message-guidelines) that align with the policy.

AI generated commit messages are not allowed.

Do not leave the first review of AI generated changes to the reviewers. Verify the changes (code review, testing, etc.) before submitting your PR. Reviewers may ask questions about your AI-assisted code, and if you cannot explain why a change was made, the PR will be closed.

When responding to review comments, you must do so without relying on AI tools. Reviewers want to engage directly with you, not with generated responses. If you do not engage directly with reviewers, the PR will be closed.

##  Testing Guidelines

* Unit tests are mandatory for new functionality and bug fixes
* Prefer table-driven unit tests with named cases and `t.Run`, covering normal behavior, meaningful boundaries, invalid input, and relevant failure paths. A standalone test is appropriate when a table would obscure a distinct lifecycle
* Use `github.com/stretchr/testify/assert` for result comparisons and independent checks, with expected values before actual values. Use `github.com/stretchr/testify/require` for setup or prerequisites when continuing would be unsafe or misleading
* Prefer semantic assertions, such as `assert.ErrorIs` for error identity and `assert.ElementsMatch` only when order is irrelevant; avoid brittle full error-string comparisons
* Isolate fixtures per case, register cleanup with `t.Cleanup`, and use `t.Parallel` only when cases do not share mutable state or external resources
* Bug fixes should include a regression test that fails without the fix; do not weaken assertions, skip failing scenarios, or add arbitrary sleeps to hide failures
* For concurrency-sensitive code, add race detector checks (`go test -race ./...`)
* Integration tests should target scenarios under `test/` or `examples/`
* For E2E changes, follow [test/e2e/README.md](./test/e2e/README.md), reuse the existing framework and Helm-based setup, and run the matching `make test-e2e-*` category
* Use bounded condition-based waits in E2E tests and collect useful failure diagnostics. Clean up owned test resources even on failure; use the same `CLUSTER_NAME` for setup and `make test-e2e-cleanup`, and never delete another user's cluster
* A distinct `CLUSTER_NAME` does not fully isolate concurrent E2E runs: setup writes `/tmp/kubeconfig-e2e`, the Makefile E2E targets read it, and cleanup removes it. Runs sharing this path can overwrite or delete each other's kubeconfig and target the wrong cluster. Serialize the entire setup/test/cleanup lifecycle across such runs, or use separate environments with isolated temporary filesystems; changing `CLUSTER_NAME` or exporting `KUBECONFIG` alone is insufficient
* For API or generated-artifact changes, run `make generate` and verify the completed, clean commit series with `make gen-check`. `make test`, `make build`, and `make gen-check` all run generation; `make build` also runs formatting and vetting. Inspect resulting working-tree changes and do not discard unrelated work to make checks pass

##  Documentation Expectations

* Update relevant docs under `docs/kthena/docs/`
* Provide getting-started examples if introducing new CRDs or CLI commands
* Refresh charts/examples under `examples/` when changing deployments
* Include release notes summary for significant changes (tag `release-note`) in PRs
* Run `make test-docs` when changing the published documentation; edits only to contributor guidance or skills do not require a Go build or E2E cluster

##  Governance and Ownership

* Maintainers are listed in the top-level [`OWNERS`](./OWNERS) file and `OWNERS` files in subdirectories
* Subsystem owners review and approve changes in their areas
* Major design decisions go through design docs in `docs/proposal/`

##  Tooling

* `make lint` runs linters (`golangci-lint`)
* `make test` runs unit tests
* `make build` produces controller binaries under `bin/`
* `make generate` regenerates codegen artifacts (CRDs, clients)
* `make gen-check` regenerates artifacts and fails if the tracked working tree differs
* `make gen-docs` generates CRD, CLI, and Helm reference documentation
* `make test-docs` type-checks and builds the Docusaurus site and checks internationalization

##  Security Reporting

* For sensitive issues, email volcano-security@googlegroups.com instead of filing a public issue
* Provide steps to reproduce, affected components, and impact assessment

##  License

By contributing, you agree that your contributions will be licensed under the Apache 2.0 License. See [LICENSE](./LICENSE) for details.
