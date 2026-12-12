# Runtime trace evidence for RCA

A Kubernetes placement edge says where something runs. A paired OpenTelemetry CLIENT/SERVER span shows an observed call. Neither alone is a propagation hypothesis. The RCA workflow can optionally read Jaeger Query API v3 and use matching calls and measured request delays to build a trace-backed propagation hypothesis with the existing causal graph. The optional lookup does not change action policies, approvals, or the workflow's leading diagnosis.

## Configure an existing Jaeger backend

Add this section to the controller configuration. The default has no endpoint and makes no trace queries.

```yaml
runtime_trace_query:
  endpoint: "https://jaeger-query.example"
  timeout: "2s"
  clock_skew: "50ms"
  collectors:
    - collector_id: Gateway-Collector
      identity:
        cluster: prod
        namespace: shop
        service: gateway
```

Bindings preserve exact collector IDs. Each anchor and both ends of a call need `service.name`, `k8s.cluster.name` and `k8s.namespace.name` (or `service.namespace` when the Kubernetes namespace attribute is absent). Application spans must propagate trace context. The controller does not derive the endpoint or bindings from requests or telemetry. Configure a read-only query endpoint for one trusted operator-owned trace domain per controller; do not point it at a shared cross-tenant trace backend. Scoped metadata and span IDs are visible to authorized RCA readers under existing controller authorization. Use TLS or trusted local/internal transport. The adapter does not take credentials in URLs or follow redirects.

This uses [Jaeger's stable trace query API](https://www.jaegertracing.io/docs/2.23/architecture/apis/#query-json-over-http), not an OTLP export endpoint or Jaeger's internal UI API. Jaeger v3 returns OTLP-shaped JSON with [hex span IDs, numeric enums and decimal-string timestamps](https://github.com/jaegertracing/jaeger-ui/blob/main/docs/rfc/0002-otel-native-jaeger-ui.md#36-otlp-parser--enrichment); configure the query base URL, not a collector ingest URL. Tempo was an alternative, but its [search and trace lookup endpoints](https://grafana.com/docs/tempo/latest/api_docs/) would require bounded per-trace lookups in addition to search.

## Evidence contract and limits

- An observed dependency retains exact caller and callee identities, the recent observation window, paired sample count, unknown-aware error observations, source time and raw span IDs. Sample P95 is omitted until there are at least 20 paired latencies; it is not a service population percentile. Reference observations come from the earlier half of the same capped investigation window.
- A propagation edge requires same-request parent linkage, in-window observations, matching operations, at least three reference samples and both latest accepted ingress requests exhibiting added wait. Server and client latency must rise by at least 20 ms or 50% of their reference median, whichever is greater. The callee must explain at least half the additional client wait, and that wait at least one third of the caller's excess. A possible origin also has elevated local time after subtracting the union of **observed** outbound calls. These are conservative deterministic gates, not probabilities or intervention evidence.
- Propagation reverses the call direction only for supported synchronous waits. Each participating service must map to a unique server invocation in each witnessing trace; repeated same-service invocations remain inspectable as dependencies but cannot be spliced into a path. Each used witness must be fresh within two minutes. A zero clock-skew allowance requires strict ordering; a positive allowance is bounded to 250 ms, never adjusts source timestamps, and cannot replace span ancestry.
- The controller performs at most two queries per investigation, with a combined default timeout of 2 seconds and maximum of 5 seconds, two concurrent investigations, no queue, no retries or redirects, 4 MiB/128 Ki JSON tokens/64 traces/4,096 spans per response, and at most 128 dependency pairs and eight graph hops. Decoding space is bounded by the response/record caps. Parent searches are capped; per-operation statistics sort bounded samples. A busy, missing, oversized or unavailable backend does not create a path.
- `runtime_trace_evidence` reports what was sampled, while `causal_path_evidence_ids` and optional `causal_path_alternatives` reference actual normalized records. Unknown coverage is not healthy. A local residual can include **uninstrumented** waits; a change in instrumentation, workload mix, or trace sampling can invalidate comparisons. Sparse, asynchronous, retried, uninstrumented, or long-running calls may remain unresolved. No additional storage or graph service is required.

## Comparable P0-A evidence

The unchanged fixed synthetic suite at `bd5cb3b` and the P0-A implementation both passed 16/16 workflow cases and 8/8 monitoring phases. Across nine diagnosis cases, ranked claims dropped from 44 to 37, mean candidate precision rose from 33.89% to 34.81%, and rank-1/rank-3 entity recall stayed 7/9. Two process cases lost a duplicate phrase the scorer counted as a matching claim; the directly attributed process remained ranked first. This change uses no new scoring thresholds, ground truth, model, or fixed Top-K. Its synonym suppression requires observed evidence coverage and the same counterevidence. The fixed suite still has no runtime trace input and its propagation score remains 0.000.

The loopback acceptance suite exercises real HTTP requests, a delay in a PostgreSQL **simulator**, actual Go SDK spans and the production query/evidence pipeline. It found all seven expected directed edges across three positive controls, with no extra edges and eight correct no-path controls. A provider-off control on the same fixtures emitted no edges (recall 0/7, precision unmeasured). These are deterministic software controls, not independent production incidents or validation of a running Jaeger deployment.

```bash
go -C backend test ./internal/controller/agentcore -run '^TestRuntimeTraceRCA' -count=1 -v
go -C backend test ./internal/controller/tracequery ./cmd/controller -count=1
make validate-effectiveness
```

The feature remains an investigation aid. It does not verify production recovery or independently authorize an action.
