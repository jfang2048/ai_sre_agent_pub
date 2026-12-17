# Runtime trace evidence for RCA

A Kubernetes placement edge says where something runs. A paired OpenTelemetry CLIENT/SERVER span shows an observed call. Neither alone establishes fault propagation. The optional Jaeger adapter gives the existing RCA graph observed synchronous calls, measured wait, and independently sampled latency transitions. It does not replace the leading diagnosis or authorize an action.

## Configure an existing Jaeger backend

The default has no endpoint and makes no trace queries. To opt in:

```yaml
runtime_trace_query:
  endpoint: "https://jaeger-query.example"
  trust_domain: "platform-prod"
  timeout: "2s"
  clock_skew: "50ms"
  collectors:
    - collector_id: Gateway-Collector
      identity:
        cluster: prod
        namespace: shop
        service: gateway
    - collector_id: Payment-Collector
      identity:
        cluster: prod
        namespace: shop
        service: payment
    - collector_id: Database-Collector
      identity:
        cluster: prod
        namespace: data
        service: payments-db
```

Use a read-only query backend isolated to one trusted deployment per controller. The ingress pipeline must set or overwrite `sre.deployment.scope`, `k8s.cluster.name` and `k8s.namespace.name` from trusted deployment metadata. A resource attribute is a filter, **not** tenant authentication. Do not configure a shared cross-tenant endpoint. The adapter rechecks returned deployment and cluster, and requires exact scoped anchor and service identities. It does not equate OpenTelemetry's logical `service.namespace` with a Kubernetes namespace. Keep collector IDs case-sensitive and use a unique `service.instance.id` per replica. Onset requires a stable instance and operation shared with the dependency witnesses. Bind participating services to permit bounded independent onset lookups; a missing binding can leave an observed dependency without a path. Raw instance IDs, operation labels, SQL, arbitrary attributes and credentials are not copied into RCA records.

This uses [Jaeger v2.23's JSON-over-HTTP query API](https://www.jaegertracing.io/docs/2.23/architecture/apis/#query-json-over-http), not OTLP ingestion or the internal UI API. The [v2.23 query parser](https://github.com/jaegertracing/jaeger/blob/v2.23.0/cmd/jaeger/internal/extension/jaegerquery/internal/apiv3/query_parser.go) documents the implemented `query.attributes` JSON map. The deployment controls endpoint, bindings and TLS. No credentials in the URL or redirection are permitted. Tempo was an alternative; [its search and trace lookup endpoints](https://grafana.com/docs/tempo/latest/api_docs/) would require a separate bounded lookup for each selected trace.

## Evidence contract and limits

- A dependency records scoped caller and callee, current window, sample completion time, paired attempts and sampled caller requests, references and freshness. A client retry does not increase the caller's request count: latency and status summaries use its latest paired attempt. Missing status remains unknown, and sample P95 is omitted until there are at least 20 observed latencies. Neither statistic estimates the unsampled population.
- Propagation requires matched parentage, operations and wait evidence from the two most recent eligible ingress samples. The callee must explain at least half the additional measured client wait, and that wait at least one third of the caller's excess. A proposed origin must also have increased local latency after subtracting the union of **observed** outbound calls. This can still include uninstrumented waits.
- A separate service query estimates a transition in completions, not the physical fault onset. At least three reference completions establish an operation- and instance-specific median. At least two distinct recent completions must exceed it by the greater of 20 ms or 50%, following a recent normal completion. Each onset record carries the median, observed value, last normal and first elevated times, interval width, method, and span references. Each propagation edge also references both matched requests. Their server completions must not precede the respective onset observations. Both source intervals expand by the configured clock error bound. Overlap, reversal, empty identity, changing replica mix, or capped observations leaves the path unresolved.
- The adapter uses two anchor windows and at most three exact follow-up lookups under one deadline (default 2 s, maximum 5 s). There are two concurrent investigations, no queue, no cache, no pagination, and no user-level retry. Each response is capped at 4 MiB, 128 Ki JSON tokens, 64 traces, 4,096 spans and 256 spans per trace. The summary caps dependency pairs at 128 and graph propagation at eight hops. Responses are decoded sequentially. Statistics sort bounded samples; span-ancestor traversal is bounded. An unavailable backend degrades to local RCA.
- `runtime_trace_evidence` reports observed dependencies; `causal_path_evidence_ids` and `causal_path_alternatives` reference the evidence behind supported hypotheses. Resource topology, unknown coverage and asynchronous or unpaired calls cannot create synchronous propagation. A DB CLIENT span alone does not establish a receiving service's identity or latency. The path is not a proof of causation or recovery.

## Storage evidence without traces

Host pressure and a downstream timeout do not prove connection pool saturation. The report can name the process that **reported** storage contention when a recent, same-collector log agrees with a measured node-level change. This annotation links to the log index and does not change ranking, confidence, or the action plan.

A process-level storage hypothesis also needs positive, source-timed process I/O and a matching process log in the last five minutes or the investigation window, whichever is shorter. A conflicting PID, ambiguous name, or receipt time alone cannot establish that match. The log remains untrusted text.

## Loopback verification

```bash
go -C backend test ./internal/controller/tracequery ./cmd/controller -count=1
go -C backend test -race -v ./internal/controller/agentcore -run '^TestRuntimeTraceRCA' -count=3
make validate-effectiveness
```

The acceptance fixture sends real HTTP requests, injects latency in a PostgreSQL **simulator**, and exports real Go OpenTelemetry SDK spans to a bounded in-process Jaeger-contract server. Independent service probes observe a transition while warmed downstream caches continue to serve normally. Requests after cache expiry reveal the subsequent transition; ordinary nested slow completions without ordered onset are a separate no-path control. Missing, stale, incomplete and duplicated observations, namespace/tenant isolation, clock skew, independent faults, and recovery are exercised. This is a software integration test, not a deployed Jaeger, real PostgreSQL, or production workload experiment.

The 2026-12-17 loopback run found all nine expected edges across four positive cases and returned no paths in twelve negative controls. These are repeated software scenarios, not independent samples of real incidents.

The separate [fixed replay](rca-evidence-validation.zh-CN.md) has no runtime traces. Compared with `bd5cb3b`, all six input and evaluation fingerprints matched. Both runs passed 8/8 monitoring phases and 16/16 workflows. Across nine diagnoses, ranked entity precision changed from 33.89% to 35.37% and top-answer entity recall from 77.78% to 88.89%. **The propagation score remained zero.** The scorer counts entity names in titles, including a process reporting a wait. This is not proof that the reporter caused the fault.
