# Kthena Configurator Skeleton

This document describes the minimal standalone skeleton for `kthena-configurator`.

## Purpose

- Provide an independent Configurator process scaffold without changing existing controller-manager flows.
- Reserve extension points for loading strategy/profile inputs and producing future policy artifacts.

## Entrypoint

- Binary: `cmd/kthena-configurator/main.go`
- Package: `pkg/configurator`

## Runtime Flags

- `--strategy-input`: path to a JSON strategy input file.
- `--dry-run`: load and log the input without publishing; it does not validate strategy compatibility.
- `--once`: run one iteration and exit.
- `--interval`: loop period when `--once=false`.

## Example

Run one dry-run iteration:

```bash
go run ./cmd/kthena-configurator --once --dry-run --strategy-input /path/to/profile.json
```

Run in loop mode:

```bash
go run ./cmd/kthena-configurator --strategy-input /path/to/profile.json --interval=30s
```

## Current Scope

- `RunOnce` and `RunLoop` are placeholders; neither mode validates or publishes a strategy.
- `Loader` currently supports file-based JSON input.
- No integration with existing controller-manager or autoscaler execution paths.