---
title: Upstream finish reasons in Kthena Router access logs
authors:
- "@btxu-db"
reviewers:
- "@LiZhenCheng9527"
approvers:
- "@YaoZengzeng"
creation-date: 2026-12-15
---

## Upstream finish reasons in Kthena Router access logs

[Issue #2433](https://github.com/volcano-sh/kthena/issues/2433) · Draft

### Summary

Add an opt-in `upstream_finish_reason` field to JSON and text access logs. Read it from `choices[].finish_reason` independently of `TokenUsage`. Omit the field when no valid reason is available.

### Motivation

Responses with HTTP 200 and 128 output tokens can end normally (`stop`), request a tool call (`tool_calls`), or hit a length limit (`length`). Operators can filter for `upstream_finish_reason=length` to find potentially truncated answers.

#### Goals

- Support JSON and streaming SSE responses on `/v1/chat/completions` and `/v1/completions` for ModelServer, InferencePool, and OpenAI-compatible ExternalModelProvider backends.
- Capture the reason even when `usage` is missing or invalid, or `includeUpstreamUsage` is off.
- Skip extra choice parsing and preserve both log formats byte for byte when disabled.

#### Non-Goals

- Keep routing, scheduling, retries, rate limiting, token accounting, forwarding, and error classification unchanged. Add no Prometheus labels.
- Preserve the original-path check for `includeUpstreamUsage`. See [issue #2436](https://github.com/volcano-sh/kthena/issues/2436) for background on HTTPRoute `URLRewrite`.
- Exclude OpenAI Responses, Anthropic Messages, Embeddings, and other APIs.
- Omit the field for disaggregated prefill/decode (PD) requests. [Decode handlers](../../pkg/kthena-router/connectors/transport.go#L170) bypass the provider parser. [Prefill responses](../../pkg/kthena-router/connectors/transport.go#L86) never reach the client and may report `length` because [`max_tokens` is set to 1](../../pkg/kthena-router/connectors/transport.go#L203). Future PD support should read only the decode response.

### Proposal

Set `accessLog.includeUpstreamFinishReason` (default `false`) independently of usage logging.

```yaml
accessLog:
  includeUpstreamUsage: false
  includeUpstreamFinishReason: true
```

With Helm, set `networking.kthenaRouter.accessLog.includeUpstreamFinishReason=true`. Restart the router after changing the ConfigMap.

The same request yields these JSON and text excerpts.

```json
{"status_code":200,"input_tokens":500,"output_tokens":128,"upstream_finish_reason":"length"}
```

```text
tokens=500/128 upstream_finish_reason=length
```

#### Risks and Mitigations

**Before upgrading**, check `accessLog.claimFields` (Helm `networking.kthenaRouter.accessLog.claimFields`). Rename any `upstream_finish_reason` output key to a name such as `jwt_finish_reason`, keep the JWT claim name, and update queries. The new key is [reserved](../../pkg/kthena-router/accesslog/claim_fields.go#L55) even when logging is off. A collision causes [validation](../../pkg/kthena-router/scheduler/plugins/conf/conf.go#L137) to fail and [prevents startup](../../pkg/kthena-router/router/router.go#L254). Include this migration in the release notes.

**On rollback**, leave the ConfigMap in place. The previous router's [`ParseRouterConfig()`](../../pkg/kthena-router/scheduler/plugins/conf/conf.go#L133) uses non-strict `yaml.Unmarshal` and ignores the new key.

### Design Details

#### 1. Enablement and URL rewrites

In Gateway API mode, the router [still proxies matching requests outside `/v1/`](../../cmd/kthena-router/app/router.go#L293). These requests [skip the access-log middleware](../../cmd/kthena-router/app/router.go#L814), so they have no `AccessLogContext` and no log entry, even if `URLRewrite` later adds the `/v1/` prefix.

For requests whose original path starts with `/v1/`, the [middleware](../../pkg/kthena-router/accesslog/middleware.go#L47) creates an `AccessLogContext` even when logging is off. In `NewRouter()`, combine the global and field settings.

```go
includeUpstreamFinishReason := accessLogConfig.Enabled &&
	routerConfig.AccessLog.IncludeUpstreamFinishReason
```

Use the original settings in `inactiveAccessLogOptions()` to warn when logging is off but the field is enabled.

Apply [`isUpstreamUsagePath()`](../../pkg/kthena-router/router/router.go#L378) to [both paths](../../pkg/kthena-router/router/router.go#L1589). Collect the reason if either matches a Completions endpoint. Skip collection if either matches `/v1/responses`. The log's `path` and the [usage check](../../pkg/kthena-router/router/router.go#L364) still use the original path. The table assumes both options are on and upstream values are valid.

| Original path | Rewritten path | Upstream counts | Finish reason |
| --- | --- | --- | --- |
| `/v1/custom/chat` | `/v1/chat/completions` | Omitted | Included |
| `/v1/completions` | `/backend/generate` | Included | Included |
| `/llm/v1/chat/completions` | `/v1/chat/completions` | No log entry | No log entry |

#### 2. Pass the flag and read the result

The forwarding function has no `Router` receiver and sees only a [`ResponseUsageParser`](../../pkg/kthena-router/providers/adapter.go#L81). Use a Gin flag to enable collection and an optional interface to retrieve the result.

```mermaid
flowchart TD
    A{Access logging and finish reason enabled for this path?} -->|Yes| K[Set Gin flag]
    A -->|No| B
    K --> B[Adapter.ResponseParser]
    B --> C[ForwardStream / ForwardBody]
    C --> D[Decode OpenAI response]
    D -->|Valid usage| E[Existing onUsage callback]
    D -->|Flag set| F[Keep first valid finish reason]
    E --> G[AccessLogContext]
    F --> H[Read FinishReasonReporter after forwarding]
    H -->|Upstream 2xx and nonempty reason| G
```

For eligible requests with a log context, `r.enableFinishReasonCollection` sets `common.CollectUpstreamFinishReasonKey` to `true` on the same Gin context used by the parser.

- [`proxyModelEndpoint()`](../../pkg/kthena-router/router/router.go#L1333) passes `decodeRequest` after `BuildDecodeRequest` and before `r.proxy` on the non-PD path.
- [`proxyExternalProvider()`](../../pkg/kthena-router/router/router.go#L1435) passes `req` before `adapter.ResponseParser` to avoid matching against the provider's base URL.

[`openAIAdapter.ResponseParser`](../../pkg/kthena-router/providers/openai.go#L59) checks the flag using the [`routerInjectedUsage(c)` pattern](../../pkg/kthena-router/providers/adapter.go#L134) and allocates a collector only when enabled. Only `*openAIUsageParser` implements this interface, returning `""` when disabled or no valid reason was found.

```go
type FinishReasonReporter interface {
	UpstreamFinishReason() string
}
```

[`forwardResponseWithUsageParser()`](../../pkg/kthena-router/router/router.go#L1652) checks the upstream status after `ForwardStream` or `ForwardBody` returns, even on error. It preserves the original forwarding error.

```go
reporter, ok := parser.(providers.FinishReasonReporter)
if ok && resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
	reason := reporter.UpstreamFinishReason()
	if ctx := accesslog.GetAccessLogContext(c); ctx != nil && reason != "" {
		ctx.SetUpstreamFinishReason(reason)
	}
}
return err
```

#### 3. Decode once and select a choice

[`ParseStreamLine()` and `ParseBody()`](../../pkg/kthena-router/providers/openai.go#L151) inspect [`openAIResponse.Choices`](../../pkg/kthena-router/providers/openai.go#L139) before the `usage.TotalTokens` check. Missing, null, or zero usage does not block collection.

On `*json.UnmarshalTypeError`, use already decoded choices and discard the usage report. On other errors, including truncated JSON, skip both. Go 1.26 and 1.27 decode `choices` after the invalid `usage` values in the test cases. Regression tests detect changes to this behavior, which `encoding/json` does not guarantee.

Select one choice per response or SSE event **before** validating its reason. Use `json.RawMessage` to distinguish a missing `index` from `null`.

| Choice index | Rule |
| --- | --- |
| One or more choices with `index: 0` | Select the first in array order, even if its reason is invalid. |
| Missing on the only choice | Treat it as zero. |
| Missing in a multi-choice array | Skip that choice and look for an explicit zero. |
| Null, non-integer, string, or nonzero | Skip that choice. |

Keep only nonempty strings up to 256 UTF-8 bytes. Preserve values such as `content_filter` and `abort` verbatim. Omit longer strings without truncating them.

When `n > 1`, a stream may send one choice per event. If the engine omits the index, this fallback can mistake another choice for choice zero. The parser has no access to `n`.

#### 4. Forwarding and retries

- [`ForwardBody()`](../../pkg/kthena-router/providers/stream.go#L114) calls `ParseBody()` only after `io.Copy` succeeds. On failure, return the error and omit the field.
- [`ForwardStream()`](../../pkg/kthena-router/providers/stream.go#L54) parses each event before [writing to the client](../../pkg/kthena-router/providers/stream.go#L62). Keep the first valid reason, even if that write fails or either side disconnects. Stop inspecting choices once captured. Later nulls, empty choices, and usage events cannot overwrite it. Preserve `SuppressLine` and `StreamCompleted()` behavior.

**No retry can inherit a reason.** By the [retry check](../../pkg/kthena-router/router/router.go#L1265), `c.Writer.Written()` is true whenever a reason has been captured. Gin's `c.Stream` flushes after every step, and both `Write()` and `Flush()` commit headers before the underlying operation. For non-streaming responses, `ParseBody()` only sees a nonempty body after `c.Writer.Write()`.

For ModelServer and InferencePool, [`doRequest()`](../../pkg/kthena-router/router/router.go#L1773) rejects non-2xx responses before [`proxyRequest()` creates a fresh parser](../../pkg/kthena-router/router/router.go#L1559). No reset is needed. ExternalModelProvider has no retry loop, but [forwards non-2xx bodies](../../pkg/kthena-router/router/router.go#L1634), so the 2xx check keeps error payloads out of this field.

#### 5. Log output

`ToAccessLogEntry()` copies `AccessLogContext.UpstreamFinishReason`. Both formats omit empty values.

- **JSON** places `UpstreamFinishReason string` immediately after `OutputTokens` with the tag `json:"upstream_finish_reason,omitempty"`.
- **Text** calls [`writeTextField()`](../../pkg/kthena-router/accesslog/logger.go#L173) after `cached_input_tokens` and before JWT claims, preserving quoting and escaping.

Keep the router's internal `finishReason` and `error.type` unchanged. For example, a client disconnect after the router reads `stop` can produce both `upstream_finish_reason=stop` and `error.type=client_cancelled`.

#### 6. Implementation scope

| Area | Changes |
| --- | --- |
| Router | Add the [option](../../pkg/kthena-router/scheduler/plugins/conf/conf.go) and [Gin key](../../pkg/kthena-router/common/types.go). Handle eligibility and logging in [router.go](../../pkg/kthena-router/router/router.go). |
| Providers | Define the interface in [adapter.go](../../pkg/kthena-router/providers/adapter.go) and implement it in [openai.go](../../pkg/kthena-router/providers/openai.go). Reuse [stream.go](../../pkg/kthena-router/providers/stream.go) unchanged. |
| Logging | Add the fields and `AccessLogContext.SetUpstreamFinishReason(reason string)` in [types.go](../../pkg/kthena-router/accesslog/types.go). Update [text formatting](../../pkg/kthena-router/accesslog/logger.go). |
| Helm | Default to `false` in the [root chart](../../charts/kthena/values.yaml) and [networking subchart](../../charts/kthena/charts/networking/values.yaml). Render the [ConfigMap's `accessLog` section](../../charts/kthena/charts/networking/templates/kthena-router/component/configmap.yaml) even when only this option is set. Edit the [subchart README](../../charts/kthena/charts/networking/README.md) manually. Regenerate the [Helm reference](../kthena/docs/reference/helm-chart-values.md) with [`make gen-docs`](../../Makefile#L53), which runs `helm-docs`. |
| Docs | Update [configuration](../kthena/docs/user-guide/config-router.md), [observability](../kthena/docs/user-guide/router-observability.md), and the [field reference](../kthena/docs/reference/router-access-log-fields.md) with scope, examples, and JWT migration guidance. |

#### Test Plan

Use table-driven unit tests and reuse the [upstream usage fixtures](../../pkg/kthena-router/router/upstream_usage_accesslog_test.go) in `upstream_finish_reason_accesslog_test.go`.

| Area | Coverage |
| --- | --- |
| Configuration | All four flag combinations, global logging off, startup notice, nil context, missing or invalid Gin flag, and optional interface support. Verify defaults and combinations with `helm template`. |
| Choices | Reordered, interleaved, missing, and invalid indices. For duplicate zeros, `length` then `stop` yields `length`. Null then `stop` yields no reason for that event. Check custom values and the 256/257-byte boundary. |
| Usage | Test missing, null, and zero usage. Place `usage` before and after `choices` with `completion_tokens: "12"`, `total_tokens: 1.5`, or `usage: "bad"`. Keep valid reasons, discard invalid usage, and skip truncated JSON. |
| Paths | Cover both endpoints and formats on all three backends, [standard-to-custom](../../pkg/kthena-router/router/router_test.go#L2164) and [custom-to-standard](../../pkg/kthena-router/router/router_test.go#L2250) rewrites, original logged paths, and protocol exclusions. Verify the listener skips non-`/v1/` paths. |
| Retries | A 500 with `length` followed by a 200 logs only the second result. A failed first SSE write retains the parsed reason with `Written() == true` and no retry. External non-2xx responses keep `upstream_response` and omit the reason. |
| Compatibility | Check field order, escaping, byte-for-byte logs when disabled, and JWT collisions with either setting. Compare forwarded bytes, status, headers, errors, filtering, completion, `onUsage` calls, rate limits, metrics, backend choice, and attempt counts. |

Benchmark SSE time and allocations with collection disabled, before capture, and after capture.

### Alternatives

Storing the reason in `TokenUsage` loses it when `onUsage` never runs. A separate decoder would parse each event twice. Extending `ResponseUsageParser` would require changes to unrelated protocols.
