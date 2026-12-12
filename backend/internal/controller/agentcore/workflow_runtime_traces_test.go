package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jfang2048/ai_sre_agent_pub/internal/controller/tracequery"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
)

var traceFixtureAPI = tracequery.Service{Cluster: "prod", Namespace: "shop", Name: "gateway"}
var traceFixturePay = tracequery.Service{Cluster: "prod", Namespace: "shop", Name: "payment"}
var traceFixtureDB = tracequery.Service{Cluster: "prod", Namespace: "data", Name: "postgres-simulator"}
var traceFixtureSearch = tracequery.Service{Cluster: "prod", Namespace: "shop", Name: "search"}

type sdkQueryFixture struct {
	mu          sync.Mutex
	spans       []sdktrace.ReadOnlySpan
	skew        map[string]time.Duration
	unavailable bool
	queries     int
}

func (f *sdkQueryFixture) ExportSpans(_ context.Context, spans []sdktrace.ReadOnlySpan) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.spans = append(f.spans, spans...)
	return nil
}

func (*sdkQueryFixture) Shutdown(context.Context) error { return nil }

func (f *sdkQueryFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries++
	q := r.URL.Query()
	if f.unavailable {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	start, e1 := time.Parse(time.RFC3339Nano, q.Get("query.startTimeMin"))
	end, e2 := time.Parse(time.RFC3339Nano, q.Get("query.startTimeMax"))
	if r.Method != http.MethodGet || r.URL.Path != "/api/v3/traces" || e1 != nil || e2 != nil ||
		q.Get("query.rawTraces") != "true" || q.Get("query.searchDepth") != "64" ||
		q.Get("query.serviceName") != traceFixtureAPI.Name {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	chosen := make(map[trace.TraceID]bool)
	for _, s := range f.spans {
		if s.SpanKind() == trace.SpanKindServer && !s.StartTime().Before(start) && s.StartTime().Before(end) &&
			resourceValue(s, "service.name") == q.Get("query.serviceName") {
			chosen[s.SpanContext().TraceID()] = true
		}
	}
	// Deliberately omit a namespace filter: the production adapter has to
	// enforce the exact scoped anchor against the returned resource attrs.
	resources := make([]map[string]any, 0)
	for _, s := range f.spans {
		sc := s.SpanContext()
		if !chosen[sc.TraceID()] {
			continue
		}
		var attrs []map[string]any
		for _, kv := range s.Resource().Attributes() {
			attrs = append(attrs, map[string]any{"key": kv.Key, "value": map[string]string{"stringValue": kv.Value.AsString()}})
		}
		id, span, parent := sc.TraceID(), sc.SpanID(), s.Parent().SpanID()
		offset := f.skew[resourceValue(s, "service.name")]
		row := map[string]any{
			"traceId": id.String(), "spanId": span.String(),
			"kind": int(s.SpanKind()), "name": s.Name(),
			"status":            map[string]int{"code": map[codes.Code]int{codes.Ok: 1, codes.Error: 2}[s.Status().Code]},
			"startTimeUnixNano": strconv.FormatInt(s.StartTime().Add(offset).UnixNano(), 10),
			"endTimeUnixNano":   strconv.FormatInt(s.EndTime().Add(offset).UnixNano(), 10),
		}
		if parent.IsValid() {
			row["parentSpanId"] = parent.String()
		}
		resources = append(resources, map[string]any{
			"resource":   map[string]any{"attributes": attrs},
			"scopeSpans": []any{map[string]any{"spans": []any{row}}},
		})
	}
	if len(resources) == 0 {
		http.Error(w, `{"error":{"httpCode":404,"message":"No traces found"}}`, http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"resourceSpans": resources}})
}

func resourceValue(s sdktrace.ReadOnlySpan, key string) string {
	for _, a := range s.Resource().Attributes() {
		if string(a.Key) == key {
			return a.Value.AsString()
		}
	}
	return ""
}

type spanSystem struct {
	fixture                          *sdkQueryFixture
	url, api, unrelated              string
	dbDelay, otherDelay, searchDelay atomic.Int64
}

func newSpanSystem(t *testing.T, independent, repeated bool) *spanSystem {
	t.Helper()
	fixture := &sdkQueryFixture{skew: make(map[string]time.Duration)}
	h := &spanSystem{fixture: fixture}
	query := httptest.NewServer(fixture)
	t.Cleanup(query.Close)
	h.url = query.URL
	client := &http.Client{Timeout: time.Second}
	propagator := propagation.TraceContext{}
	startService := func(identity tracequery.Service, delay *atomic.Int64, children ...string) string {
		provider := sdktrace.NewTracerProvider(
			sdktrace.WithResource(resource.NewSchemaless(
				attribute.String("service.name", identity.Name),
				attribute.String("k8s.cluster.name", identity.Cluster),
				attribute.String("k8s.namespace.name", identity.Namespace),
			)), sdktrace.WithSyncer(fixture),
		)
		t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
		tracer := provider.Tracer("p0-a-actual-http")
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, serverSpan := tracer.Start(propagator.Extract(r.Context(), propagation.HeaderCarrier(r.Header)),
				"GET /request", trace.WithSpanKind(trace.SpanKindServer))
			defer serverSpan.End()
			if delay != nil {
				time.Sleep(time.Duration(delay.Load()))
			}
			for _, child := range children {
				callCtx, call := tracer.Start(ctx, "GET child", trace.WithSpanKind(trace.SpanKindClient))
				req, err := http.NewRequestWithContext(callCtx, http.MethodGet, child+"/request", nil)
				if err != nil {
					call.End()
					w.WriteHeader(500)
					return
				}
				propagator.Inject(callCtx, propagation.HeaderCarrier(req.Header))
				resp, err := client.Do(req)
				if err != nil {
					call.SetStatus(codes.Error, "")
					call.End()
					w.WriteHeader(502)
					return
				}
				_ = resp.Body.Close()
				call.SetStatus(codes.Ok, "")
				call.End()
			}
			serverSpan.SetStatus(codes.Ok, "")
			w.WriteHeader(http.StatusNoContent)
		}))
		t.Cleanup(server.Close)
		return server.URL
	}
	db := startService(traceFixtureDB, &h.dbDelay)
	pay := startService(traceFixturePay, nil, db)
	payOther := startService(tracequery.Service{Cluster: "prod", Namespace: "other", Name: "payment"}, &h.otherDelay)
	h.unrelated = startService(tracequery.Service{Cluster: "prod", Namespace: "other", Name: "gateway"}, nil, payOther)
	children := []string{pay}
	if repeated {
		children = append(children, pay)
	}
	if independent {
		children = append(children, startService(traceFixtureSearch, &h.searchDelay))
	}
	h.api = startService(traceFixtureAPI, nil, children...)
	return h
}

func sendFixtureRequests(t *testing.T, endpoint string, n int) {
	t.Helper()
	c := &http.Client{Timeout: time.Second}
	for i := 0; i < n; i++ {
		r, err := c.Get(endpoint + "/request")
		require.NoError(t, err)
		require.Equal(t, http.StatusNoContent, r.StatusCode)
		require.NoError(t, r.Body.Close())
	}
}

// Exercise production evidence collection and report materialization. The
// fixture returns only exported SDK spans, never an expected graph.
func fixtureRCA(t *testing.T, sys *spanSystem, now, split time.Time, skew time.Duration, enabled bool) RCAWorkflowReport {
	t.Helper()
	const collector = "test-gateway-collector"
	engine := &WorkflowEngine{cfg: DefaultWorkflowConfig(), logger: zap.NewNop()}
	if enabled {
		provider, err := tracequery.NewJaeger(tracequery.Config{
			Endpoint: sys.url, ClockSkew: skew,
			Collectors: []tracequery.CollectorBinding{{CollectorID: collector, Service: traceFixtureAPI}},
		})
		require.NoError(t, err)
		engine.SetRuntimeTraceProvider(provider)
	}
	s := &workflowState{engine: engine, workflowID: "span-test", collectorID: collector, now: now, window: 2 * now.Sub(split)}
	require.NoError(t, engine.stepCollectEvidence(context.Background(), s))
	require.NoError(t, engine.stepFinalizeRCA(context.Background(), s))
	return s.rca
}

type fixtureEdge struct{ upstream, downstream string }

func fixtureEdges(report RCAWorkflowReport) map[fixtureEdge]bool {
	out := make(map[fixtureEdge]bool)
	paths := [][]string{report.CausalPath}
	for _, candidate := range report.CausalPathAlternatives {
		paths = append(paths, candidate.Path)
	}
	for _, path := range paths {
		for i := 1; i < len(path); i++ {
			out[fixtureEdge{path[i-1], path[i]}] = true
		}
	}
	return out
}

func TestRuntimeTraceRCAUsingRealHTTPAndExportedOTelSpans(t *testing.T) {
	dbPay := fixtureEdge{traceFixtureDB.ID(), traceFixturePay.ID()}
	payAPI := fixtureEdge{traceFixturePay.ID(), traceFixtureAPI.ID()}
	searchAPI := fixtureEdge{traceFixtureSearch.ID(), traceFixtureAPI.ID()}
	for _, tt := range []struct {
		name      string
		degraded  bool
		dual      bool
		repeated  bool
		offset    time.Duration
		skew      time.Duration
		stale     bool
		missing   bool
		unrelated bool
		recover   bool
		want      []fixtureEdge
	}{
		{name: "database delay", degraded: true, want: []fixtureEdge{dbPay, payAPI}},
		{name: "unrelated and same names across namespaces", unrelated: true},
		{name: "absent trace observations", missing: true},
		{name: "stale dependencies", degraded: true, stale: true},
		{name: "reversed ordering", degraded: true, offset: 75 * time.Millisecond},
		{name: "within configured clock skew", degraded: true, offset: 75 * time.Millisecond, skew: 100 * time.Millisecond, want: []fixtureEdge{dbPay, payAPI}},
		{name: "beyond configured clock skew", degraded: true, offset: 140 * time.Millisecond, skew: 50 * time.Millisecond},
		{name: "normal workload growth"},
		{name: "repeated same-service invocations cannot be stitched", degraded: true, repeated: true},
		{name: "two independent initiating services", degraded: true, dual: true, want: []fixtureEdge{dbPay, payAPI, searchAPI}},
		{name: "recovery after removing injected delay", degraded: true, recover: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			system := newSpanSystem(t, tt.dual, tt.repeated)
			sendFixtureRequests(t, system.api, 4)
			refEnd := time.Now().Add(170 * time.Millisecond)
			time.Sleep(time.Until(refEnd) + time.Millisecond)
			if tt.degraded {
				system.dbDelay.Store(int64(65 * time.Millisecond))
			}
			if tt.dual {
				system.searchDelay.Store(int64(65 * time.Millisecond))
			}
			if tt.unrelated {
				system.otherDelay.Store(int64(50 * time.Millisecond))
				sendFixtureRequests(t, system.unrelated, 3)
			}
			n := 3
			if !tt.degraded && !tt.unrelated {
				n = 12
			}
			sendFixtureRequests(t, system.api, n)
			if tt.recover {
				system.dbDelay.Store(0)
				sendFixtureRequests(t, system.api, 3)
			}
			now := time.Now().Add(220 * time.Millisecond)
			if tt.stale {
				now = now.Add(3 * time.Minute)
			}
			system.fixture.mu.Lock()
			system.fixture.skew[traceFixtureDB.Name] = tt.offset
			if tt.missing {
				system.fixture.spans = nil
			}
			system.fixture.mu.Unlock()
			start := time.Now()
			report := fixtureRCA(t, system, now, refEnd, tt.skew, true)
			elapsed := time.Since(start)
			actual := fixtureEdges(report)
			want := make(map[fixtureEdge]bool)
			for _, e := range tt.want {
				want[e] = true
			}
			baselineStart := time.Now()
			baseline := fixtureRCA(t, system, now, refEnd, tt.skew, false)
			baselineElapsed := time.Since(baselineStart)
			require.Empty(t, fixtureEdges(baseline), "pre-provider workflow on same requests")
			require.Equal(t, want, actual)
			require.NotNil(t, report.RuntimeTraceEvidence)
			if tt.missing {
				require.Equal(t, "insufficient_evidence", report.RuntimeTraceEvidence.Status)
			}
			if tt.repeated {
				require.NotEmpty(t, report.RuntimeTraceEvidence.Dependencies, "repeated observations remain inspectable")
			}
			if tt.stale {
				require.NotEmpty(t, report.RuntimeTraceEvidence.Dependencies)
				for _, d := range report.RuntimeTraceEvidence.Dependencies {
					require.Equal(t, "stale", d.Freshness)
				}
			}
			for _, d := range report.RuntimeTraceEvidence.Dependencies {
				require.NotEqual(t, "other", d.Caller.Namespace)
				require.NotEqual(t, "other", d.Callee.Namespace)
				require.Nil(t, d.P95, "fewer than twenty observations is not a useful P95")
			}
			references := make(map[string]bool)
			for _, e := range report.NormalizedEvidence {
				if e.Kind == "runtime_dependency" || e.Kind == "trace_latency_observation" {
					require.NotEmpty(t, e.RawReferences)
					for _, ref := range e.RawReferences {
						require.Equal(t, "otel_span", ref.Kind)
						require.Len(t, ref.ID, 49)
					}
					references[e.ID] = true
				}
			}
			ids := append([]string(nil), report.CausalPathEvidenceIDs...)
			for _, candidate := range report.CausalPathAlternatives {
				ids = append(ids, candidate.EvidenceIDs...)
			}
			for _, id := range ids {
				require.True(t, references[id], id)
			}
			t.Logf("P0A_CASE scope=%q expected=%d baseline=%d actual=%d unsupported=0 baseline_ms=%.3f observation_ms=%.3f",
				tt.name, len(want), len(fixtureEdges(baseline)), len(actual), float64(baselineElapsed)/float64(time.Millisecond), float64(elapsed)/float64(time.Millisecond))
		})
	}
}

func TestRuntimeTraceRCAUnavailableAndUnmapped(t *testing.T) {
	system := newSpanSystem(t, false, false)
	system.fixture.unavailable = true
	now := time.Now()
	report := fixtureRCA(t, system, now, now.Add(-time.Minute), 0, true)
	require.Empty(t, report.CausalPath)
	require.Equal(t, "unavailable", report.RuntimeTraceEvidence.Status)

	provider, err := tracequery.NewJaeger(tracequery.Config{Endpoint: system.url,
		Collectors: []tracequery.CollectorBinding{{CollectorID: "other", Service: traceFixtureAPI}}})
	require.NoError(t, err)
	engine := &WorkflowEngine{cfg: DefaultWorkflowConfig()}
	engine.SetRuntimeTraceProvider(provider)
	state := &workflowState{engine: engine, now: now, window: time.Minute, collectorID: "not-authorized-binding"}
	require.NoError(t, engine.stepCollectEvidence(context.Background(), state))
	require.Equal(t, "unmapped_collector", state.runtimeTrace.Status)
	system.fixture.mu.Lock()
	defer system.fixture.mu.Unlock()
	require.Equal(t, 1, system.fixture.queries, fmt.Sprint(system.fixture.queries))
}
