# Continuous Integration

Open the **Checks** tab on your pull request and expand the first failing step.
Run the corresponding command below from the repository root. The
[workflow files](https://github.com/volcano-sh/kthena/tree/main/.github/workflows)
select checks by target branch and changed paths. For example, a pull request
that only edits this page runs the documentation checks and skips the Go and
end-to-end tests.

## Go and Helm

Use the Go version in [go.mod](https://github.com/volcano-sh/kthena/blob/main/go.mod)
and install Helm 3. The [Go Check](https://github.com/volcano-sh/kthena/blob/main/.github/workflows/go-check.yml)
and [Go Test](https://github.com/volcano-sh/kthena/blob/main/.github/workflows/go-tests.yml)
workflows run separate checks.

Start with a clean working tree. `make gen-check`, `make test`, and `make build`
all run `make generate` first. They can modify generated files even if the
tests or build never start.

| Failing step | Local command |
| --- | --- |
| helm lint | `helm lint charts/kthena` |
| Build Kthena | `make gen-check` |
| golangci-lint | `make lint` |
| Run Unit Tests | `make test` |
| Check coverage threshold | `go tool cover -func=cover.out` after `make test` |

The **Build Kthena** step runs `git diff --exit-code` after generation,
so unrelated edits can also cause it to fail.
If generation leaves a diff, inspect it with `git diff`, include the relevant
generated files in your commits, and rerun `make gen-check`. To compile the
binaries locally, run `make build`.

For a coverage failure, check the `total` line against the 10% threshold.
Use the per-function results above it to find untested code. The unit test
target excludes the E2E suite and generated clients under `client-go/`.

## Python

For [Python Test](https://github.com/volcano-sh/kthena/blob/main/.github/workflows/python-tests.yml),
use a Python 3.12 virtual environment on Linux. The downloader uses `fcntl`
for file locking. The development requirements include the runtime dependencies.

```bash
python -m pip install -r python/kthena/downloader/requirements.txt \
  -r python/kthena/runtime/requirements-dev.txt coverage
coverage run -m pytest
coverage report --fail-under=60
```

To reproduce [Python Lint](https://github.com/volcano-sh/kthena/blob/main/.github/workflows/python-lint.yml),
run `make lint-python` in a Python 3.10 environment. This target installs and runs Ruff.

## Documentation

[Documentation Test](https://github.com/volcano-sh/kthena/blob/main/.github/workflows/docs-tests.yml)
checks changes under `docs/kthena/`. Use Node.js 24.5.0 and install the locked
dependencies before running the checks.

```bash
(cd docs/kthena && npm ci)
make test-docs
```

The target runs `npm run typecheck`, `npm run build`, and `npm run test:i18n`
in order. If you rerun the internationalization tests separately, rebuild the
site first. The tests read the generated HTML in `docs/kthena/build/`.

## End-to-end tests

The [E2E Tests](https://github.com/volcano-sh/kthena/blob/main/.github/workflows/e2e-tests.yml)
workflow runs each category on a separate runner. Match the category in the
job name to the Make target in the [E2E guide](https://github.com/volcano-sh/kthena/blob/main/test/e2e/README.md).

For local runs, install Docker, Kind, kubectl, Helm, curl, and the Go version
listed in [go.mod](https://github.com/volcano-sh/kthena/blob/main/go.mod).
The setup script uses Go to install `cmctl` and curl to download the Volcano manifest.

If runs share `/tmp/kubeconfig-e2e`, finish cleanup for one run before starting
setup for the next, even when the clusters have different names. Setup overwrites
this file and cleanup removes it.

To reproduce **E2E (router)**, choose an unused Kind cluster name and run
these commands in the same shell.

```bash
export CLUSTER_NAME=kthena-router-local
make test-e2e-router
```

If the test fails, inspect the cluster before cleanup. For failures in CI,
look for the `e2e-logs-<category>-<run-id>` artifact on the workflow run.

After a local run, use `make test-e2e-cleanup` in the same shell to delete
the cluster you created, even if the test failed.
