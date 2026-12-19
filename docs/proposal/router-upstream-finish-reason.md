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

#### 2. Pass the collection flag and single-choice hint

The forwarding function has no `Router` receiver and sees only a [`ResponseUsageParser`](../../pkg/kthena-router/providers/adapter.go#L81). Pass the collection flag and single-choice hint through the Gin context and retrieve the result through an optional interface.

```mermaid
flowchart TD
    A{Access logging and finish reason enabled for this path?} -->|Yes| K[Set collection flag and single-choice hint]
    A -->|No| B
    K --> B[Adapter.ResponseParser]
    B --> C[ForwardStream / ForwardBody]
    C --> D[Decode OpenAI response]
    D -->|Valid usage| E[Existing onUsage callback]
    D -->|Flag set| F[Keep first valid reason for choice zero]
    E --> G[AccessLogContext]
    F --> H[Read FinishReasonReporter after forwarding]
    H -->|Upstream 2xx and nonempty reason| G
```

For eligible requests with a log context, `r.enableFinishReasonCollection(c, req, modelRequest)` sets `common.CollectUpstreamFinishReasonKey` to `true` and stores a boolean hint in `common.SingleChoiceRequestKey`. Both proxy paths pass the parsed `modelRequest` alongside the request used for path checks.

- [`proxyModelEndpoint()`](../../pkg/kthena-router/router/router.go#L1333) passes `decodeRequest` after `BuildDecodeRequest` and before `r.proxy` on the non-PD path.
- [`proxyExternalProvider()`](../../pkg/kthena-router/router/router.go#L1435) passes `req` before `adapter.ResponseParser` to avoid matching against the provider's base URL.

[`ParseModelRequest`](../../pkg/kthena-router/router/router.go#L1071) uses `json.Decoder.UseNumber`. Set the hint to `true` if the parsed request omits `n` (default `1`) or `modelRequest["n"]` is a `json.Number` whose `Int64()` returns `1` without error. An unavailable request, `n > 1`, `n: null`, or an invalid value leaves the hint `false`. This check does not change the upstream request.

[`openAIAdapter.ResponseParser`](../../pkg/kthena-router/providers/openai.go#L59) follows the [`routerInjectedUsage(c)` pattern](../../pkg/kthena-router/providers/adapter.go#L134). When collection is enabled, it initializes the collector with `c.GetBool(common.SingleChoiceRequestKey)`. A missing or invalid hint defaults to `false`. Only `*openAIUsageParser` implements the following interface, returning `""` when disabled or no valid reason was found.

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

#### 3. Decode the response and select choice zero

[`ParseStreamLine()` and `ParseBody()`](../../pkg/kthena-router/providers/openai.go#L151) normally decode each SSE event or JSON body once. Inspect [`openAIResponse.Choices`](../../pkg/kthena-router/providers/openai.go#L139) before the `usage.TotalTokens` check so missing, null, or zero usage does not block collection.

On `*json.UnmarshalTypeError`, discard the usage report. If collection is disabled or a reason has already been captured, stop processing this payload. Otherwise, reuse any choices already decoded. If `len(response.Choices) == 0`, decode the same payload **once more** into a fresh struct containing only `Choices []json.RawMessage`. This recovers choices even if the first decode stopped at an invalid `usage` field.

Apply the same selection rules to recovered choices. If the fallback fails or finds no choices, skip this payload. For any other error, including truncated JSON, skip both usage and choices without a fallback.

Both entry points call `p.decodeResponse(payload, streaming)`, which decodes into `openAIResponse` and calls `p.observeResponse(payload, response.Choices, err, streaming)`. Only the fallback decodes into `choicesOnlyResponse`. Route both whole-payload decodes through `p.decodePayload`. It defaults to `json.Unmarshal` and lets tests inject a counting function via the parser's private `unmarshal func([]byte, any) error` field.

An SSE event can contain just one choice from a multi-choice request. **Ambiguous streams require an explicit `index: 0`** in the event. Select a choice before validating its reason. Use `json.RawMessage` to distinguish a missing `index` from `null`.

| Choice index | Rule |
| --- | --- |
| One or more choices with `index: 0` | Select the first in array order, even if its reason is invalid. |
| Missing on the only choice in a non-streaming body | Treat it as zero. |
| Missing on the only choice in an SSE event | Treat it as zero only when the single-choice hint is true. Otherwise ignore the choice and keep reading. |
| Missing in a multi-choice array | Skip that choice and look for an explicit zero. |
| Null, non-integer, string, or nonzero | Skip that choice. |

Keep only nonempty strings up to 256 UTF-8 bytes. Preserve values such as `content_filter` and `abort` verbatim. Omit longer strings without truncating them.

Only a valid reason for choice zero ends collection. If the stream ends without one, omit `upstream_finish_reason`.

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
| Router | Add the [option](../../pkg/kthena-router/scheduler/plugins/conf/conf.go) and [Gin keys](../../pkg/kthena-router/common/types.go) for collection and the single-choice hint. Handle eligibility, the hint, and logging in [router.go](../../pkg/kthena-router/router/router.go). |
| Providers | Define the interface in [adapter.go](../../pkg/kthena-router/providers/adapter.go). Implement the collector, choice selection, and choices-only fallback in [openai.go](../../pkg/kthena-router/providers/openai.go). Reuse [stream.go](../../pkg/kthena-router/providers/stream.go) unchanged. |
| Logging | Add the fields and `AccessLogContext.SetUpstreamFinishReason(reason string)` in [types.go](../../pkg/kthena-router/accesslog/types.go). Update [text formatting](../../pkg/kthena-router/accesslog/logger.go). |
| Helm | Default to `false` in the [root chart](../../charts/kthena/values.yaml) and [networking subchart](../../charts/kthena/charts/networking/values.yaml). Render the [ConfigMap's `accessLog` section](../../charts/kthena/charts/networking/templates/kthena-router/component/configmap.yaml) even when only this option is set. Edit the [subchart README](../../charts/kthena/charts/networking/README.md) manually. Regenerate the [Helm reference](../kthena/docs/reference/helm-chart-values.md) with [`make gen-docs`](../../Makefile#L53), which runs `helm-docs`. |
| Docs | Update [configuration](../kthena/docs/user-guide/config-router.md), [observability](../kthena/docs/user-guide/router-observability.md), and the [field reference](../kthena/docs/reference/router-access-log-fields.md) with scope, examples, and JWT migration guidance. |

#### Test Plan

Use table-driven tests. Exercise parsing and forwarding directly in the `providers` package.

| Area | Coverage |
| --- | --- |
| Configuration | All four flag combinations, global logging off, startup notice, nil context, missing or invalid Gin flag, and optional interface support. Verify defaults and combinations with `helm template`. |
| Choices | Reordered, interleaved, missing, and invalid indices. For duplicate zeros, `length` then `stop` yields `length`. Null then `stop` yields no reason for that event. |
| Reason values | Omit missing, null, empty (`""`), and non-string (`42`) reasons. In SSE, a later `index: 0` event with `stop` must still be accepted. Check custom strings and the 256/257-byte UTF-8 boundary. |
| Missing index | Accept a sole unindexed choice in a JSON body. For SSE, accept it with omitted `n` or `n: 1`. Require explicit zero for `n: 2`, `n: null`, `n: "1"`, or a missing or invalid hint. |
| Usage | Pass real payloads to `ParseStreamLine` and `ParseBody`. Test missing, null, and zero usage. Place `usage` before and after `choices` with `completion_tokens: "12"`, `total_tokens: 1.5`, or `usage: "bad"`. Expect the valid reason, `HasUsage == false`, and `ok == false`. Truncated JSON yields neither a reason nor usage. Without a valid report, forwarding must never call `onUsage`. |
| SSE forwarding | Send `stop` then `length` for choice zero in separate events. Keep `stop`. Interrupt before and after capture using [`cutOffReader`](../../pkg/kthena-router/providers/stream_test.go#L44) (`io.ErrUnexpectedEOF`) or a client disconnect before `[DONE]` (`context.Canceled`). Omit the reason before capture and retain it afterwards. |
| Body forwarding | Have `cutOffReader` deliver a complete JSON body with a valid reason, then fail `io.Copy`. `ForwardBody` must return `io.ErrUnexpectedEOF`, skip `ParseBody` and `onUsage`, and leave the reason unset. |
| Log output and JWT claims | Check field order, escaping, omission of empty values, and byte-for-byte compatibility when disabled. With the feature on and off, reject `upstream_finish_reason` as an `accessLog.claimFields` key. Rename only the output key to `jwt_finish_reason` and verify that the mapping passes validation with the original JWT claim name. |

**Count decodes at both parser entry points.** Give each case a fresh parser and count whole-payload decodes by destination type. Exclude reads of individual fields. The example clears `Choices` after verifying the real type error to simulate a decoder stopping at `usage`, regardless of how much `json.Unmarshal` recovered.

```go
payload := []byte(`{"usage":"bad","choices":[{"index":0,"finish_reason":"stop"}]}`)
for _, streaming := range []bool{true, false} {
	p := &openAIUsageParser{finishReason: &finishReasonCollector{}}
	var full, fallback int
	p.unmarshal = func(b []byte, dst any) error {
		err := json.Unmarshal(b, dst)
		switch v := dst.(type) {
		case *openAIResponse:
			full++
			var typeErr *json.UnmarshalTypeError
			require.ErrorAs(t, err, &typeErr)
			v.Choices = nil
		case *choicesOnlyResponse:
			fallback++
		default:
			t.Fatalf("unexpected decode target %T", dst)
		}
		return err
	}

	if streaming {
		result := p.ParseStreamLine("data: " + string(payload))
		assert.False(t, result.HasUsage)
	} else {
		_, ok := p.ParseBody(payload)
		assert.False(t, ok)
	}
	assert.Equal(t, 1, full)
	assert.Equal(t, 1, fallback)
	assert.Equal(t, "stop", p.UpstreamFinishReason())
}
```

Exercise each case through both entry points. Keep the first decode's result intact for real payloads and set `Choices` explicitly for simulated results. During code review, check for direct calls that bypass `decodePayload` and its counters.

| Case | Full decodes | Choices-only decodes | Expected reason |
| --- | ---: | ---: | --- |
| Valid JSON with a valid reason or empty choices | 1 | 0 | Decoded reason or absent, respectively |
| Truncated JSON | 1 | 0 | Absent |
| Type error with no recovered choices and collection disabled or a reason already captured | 1 | 0 | Absent when disabled, otherwise unchanged |
| `index: 0` with `length` before malformed `usage`, or the same choice supplied as a simulated partial result | 1 | 0 | `length` |
| Malformed `usage` before valid `choices` with `index: 0` and `stop` | 1 | 0 if choices were recovered, otherwise 1 | `stop` |
| Simulated type error with no recovered choices and explicit `index: 0` as above | 1 | 1 | `stop` |
| Same simulation with `choices: []` or `choices: "bad"` | 1 | 1 | Absent |
| Same simulation with a sole unindexed choice carrying `length` | 1 | 1 | Absent for ambiguous SSE, `length` for a JSON body |

**Listener middleware test.** In `cmd/kthena-router/app`, use the [Gateway listener](../../cmd/kthena-router/app/router_listener_test.go#L233) so [`AccessLogMiddleware`](../../cmd/kthena-router/app/router.go#L814) sees the original path. Before calling `NewRouter`, enable JSON logging (`ACCESS_LOG_ENABLED=true`, `ACCESS_LOG_FORMAT=json`) and point `ACCESS_LOG_OUTPUT` at a temporary file.

1. Register an [HTTPRoute, InferencePool, and Pod](../../pkg/kthena-router/router/router_test.go#L2266) backed by an `httptest.Server`. Attach the route to `default/gateway` with two rules targeting the same pool. The first matches the `/llm/v1` prefix and uses `URLRewrite` with `ReplaceFullPath` set to `/v1/chat/completions`. The second matches `/v1/chat/completions` exactly and forwards it unchanged.
2. Send authenticated POST requests to `/llm/v1/chat/completions` and `/v1/chat/completions` through `newListenerHandler` with distinct `x-request-id` values. Require HTTP 200 for both and verify that the backend received each ID exactly once at `/v1/chat/completions`.
3. Read the JSON log file. Require exactly one entry with the direct request's `request_id` and `path`. The rewritten request's ID must be absent.

**Router integration tests.** Reuse the [upstream usage fixtures](../../pkg/kthena-router/router/upstream_usage_accesslog_test.go) in `upstream_finish_reason_accesslog_test.go`.

| Area | Coverage |
| --- | --- |
| Paths | Cover both endpoints and formats on all three backends. For [standard-to-custom](../../pkg/kthena-router/router/router_test.go#L2164) and [custom-to-standard](../../pkg/kthena-router/router/router_test.go#L2250) rewrites, check the original logged path and the separate rules for usage and finish reasons. |
| Exclusions | Omit the field for disaggregated PD requests even when prefill reports `length` and decode reports `stop`. Also omit it for Anthropic Messages, Embeddings, and requests with `/v1/responses` on either path. |
| Retries | Use the [two-Pod setup](../../pkg/kthena-router/router/router_test.go#L3247). Return a 500 with `length` for choice zero, then a 200 with `stop` or no finish reason. Assert exactly two attempts in both cases. The first case logs `stop`. The second must omit `upstream_finish_reason` to catch a leaked `length`. |
| Failed SSE write | Reuse the two Pods with `stream: true`. Embed [`closeNotifyRecorder`](../../pkg/kthena-router/router/router_test.go#L173), keep its `CloseNotify()` channel open, and make the first `Write` return `(0, io.ErrClosedPipe)`. Put `index: 0` and `stop` on the first data line. Assert `io.ErrClosedPipe`, `c.Writer.Written() == true`, and exactly one request to the first Pod only. At the [handler](../../pkg/kthena-router/router/router.go#L958), check `accessCtx.Error.Type == "proxy"` and the retained `stop`. |
| External errors | For a non-2xx response containing a valid reason, assert one attempt, unchanged response bytes, `upstream_response`, and no finish reason in the log. |
| Compatibility | Compare forwarded bytes, status, headers, errors, filtering, completion, `onUsage` calls, token counts, rate limits, metrics, backend choice, and attempt counts with the feature on and off. |

**SSE ordering regression.** Exercise both proxy paths with `stream: true` and `n: 2`. Send `length` from choice 1 without an index, then `stop` with an explicit `index: 0`.

```text
data: {"choices":[{"finish_reason":"length"}]}

data: {"choices":[{"index":0,"finish_reason":"stop"}]}

data: [DONE]
```

In the parser unit test, assert that the first event leaves the collector empty and the second sets `stop`. On both proxy paths, check the final log for `upstream_finish_reason=stop`. Repeat without the second event and assert that the field is absent. With `n: 1` or `n` omitted, the same unindexed event alone should log `length`.

Benchmark SSE time and allocations with collection disabled, before capture, and after capture.

### Alternatives

Storing the reason in `TokenUsage` loses it when `onUsage` never runs. Unconditionally decoding choices separately would parse each event twice. Extending `ResponseUsageParser` would require changes to unrelated protocols.
