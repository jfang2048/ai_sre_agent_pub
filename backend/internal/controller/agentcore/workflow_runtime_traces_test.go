package agent

import (
	"context"
	"encoding/json"
	"errors"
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

const fixtureTrustDomain = "isolated-lab"

var traceFixtureAPI = tracequery.Service{Cluster: "prod", Namespace: "shop", Name: "gateway"}
var traceFixturePay = tracequery.Service{Cluster: "prod", Namespace: "shop", Name: "payment"}
var traceFixtureDB = tracequery.Service{Cluster: "prod", Namespace: "data", Name: "postgres-simulator"}
var traceFixtureSearch = tracequery.Service{Cluster: "prod", Namespace: "shop", Name: "search"}

type sdkQueryFixture struct {
	mu               sync.Mutex
	spans            []sdktrace.ReadOnlySpan
	skew             map[string]time.Duration
	unavailable      bool
	duplicate        bool
	dropDB           bool
	foreign          bool
	logicalNamespace bool
	queries          int
}

func (f *sdkQueryFixture) ExportSpans(_ context.Context, spans []sdktrace.ReadOnlySpan) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(spans) > 2048-len(f.spans) {
		return errors.New("fixture span budget reached")
	}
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
		q.Get("query.serviceName") == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var scope map[string]string
	if json.Unmarshal([]byte(q.Get("query.attributes")), &scope) != nil ||
		scope["sre.deployment.scope"] != fixtureTrustDomain || scope["k8s.cluster.name"] != "prod" ||
		scope["k8s.namespace.name"] == "" {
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
		if f.dropDB && s.SpanKind() == trace.SpanKindServer && resourceValue(s, "service.name") == traceFixtureDB.Name {
			continue
		}
		var attrs []map[string]any
		for _, kv := range s.Resource().Attributes() {
			key, value := string(kv.Key), kv.Value.AsString()
			if f.foreign && key == "sre.deployment.scope" {
				value = "foreign-domain"
			}
			if f.logicalNamespace && key == "k8s.namespace.name" {
				key = "service.namespace"
			}
			attrs = append(attrs, map[string]any{"key": key, "value": map[string]string{"stringValue": value}})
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
		entry := map[string]any{
			"resource":   map[string]any{"attributes": attrs},
			"scopeSpans": []any{map[string]any{"spans": []any{row}}},
		}
		resources = append(resources, entry)
		if f.duplicate {
			resources = append(resources, entry)
		}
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
	db, payment, search              string
	gatewayCache, paymentCache       atomic.Bool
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
	startService := func(identity tracequery.Service, delay *atomic.Int64, cache *atomic.Bool, children ...string) string {
		var cachedResponse atomic.Bool
		provider := sdktrace.NewTracerProvider(
			sdktrace.WithResource(resource.NewSchemaless(
				attribute.String("service.name", identity.Name),
				attribute.String("service.instance.id", identity.ID()+"-instance"),
				attribute.String("sre.deployment.scope", fixtureTrustDomain),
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
			if cache != nil && cache.Load() && cachedResponse.Load() {
				serverSpan.SetStatus(codes.Ok, "")
				w.WriteHeader(http.StatusNoContent)
				return
			}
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
			cachedResponse.Store(true)
			serverSpan.SetStatus(codes.Ok, "")
			w.WriteHeader(http.StatusNoContent)
		}))
		t.Cleanup(server.Close)
		return server.URL
	}
	h.db = startService(traceFixtureDB, &h.dbDelay, nil)
	h.payment = startService(traceFixturePay, nil, &h.paymentCache, h.db)
	payOther := startService(tracequery.Service{Cluster: "prod", Namespace: "other", Name: "payment"}, &h.otherDelay, nil)
	h.unrelated = startService(tracequery.Service{Cluster: "prod", Namespace: "other", Name: "gateway"}, nil, nil, payOther)
	children := []string{h.payment}
	if repeated {
		children = append(children, h.payment)
	}
	if independent {
		h.search = startService(traceFixtureSearch, &h.searchDelay, nil)
		children = append(children, h.search)
	}
	h.api = startService(traceFixtureAPI, nil, &h.gatewayCache, children...)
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
			Endpoint: sys.url, ClockSkew: skew, TrustDomain: fixtureTrustDomain,
			Collectors: []tracequery.CollectorBinding{
				{CollectorID: collector, Service: traceFixtureAPI}, {CollectorID: "test-payment", Service: traceFixturePay},
				{CollectorID: "test-db", Service: traceFixtureDB}, {CollectorID: "test-search", Service: traceFixtureSearch},
			},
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
		name             string
		degraded         bool
		dual             bool
		repeated         bool
		offset           time.Duration
		skew             time.Duration
		stale            bool
		missing          bool
		unrelated        bool
		recover          bool
		ordered          bool
		duplicate        bool
		incomplete       bool
		foreign          bool
		logicalNamespace bool
		want             []fixtureEdge
	}{
		{name: "database delay", degraded: true, ordered: true, want: []fixtureEdge{dbPay, payAPI}},
		{name: "unrelated and same names across namespaces", unrelated: true},
		{name: "absent trace observations", missing: true},
		{name: "nested slow completions without ordered onset", degraded: true},
		{name: "incomplete receiving trace", ordered: true, degraded: true, incomplete: true},
		{name: "identical duplicate spans count once", ordered: true, degraded: true, duplicate: true, want: []fixtureEdge{dbPay, payAPI}},
		{name: "other deployment returned by backend", ordered: true, degraded: true, foreign: true},
		{name: "logical namespace is not Kubernetes namespace", ordered: true, degraded: true, logicalNamespace: true},
		{name: "stale dependencies", degraded: true, stale: true},
		{name: "reversed ordering", degraded: true, offset: 75 * time.Millisecond},
		{name: "within configured clock skew", degraded: true, ordered: true, offset: time.Millisecond, skew: 5 * time.Millisecond, want: []fixtureEdge{dbPay, payAPI}},
		{name: "beyond configured clock skew", degraded: true, offset: 140 * time.Millisecond, skew: 50 * time.Millisecond},
		{name: "normal workload growth"},
		{name: "repeated same-service invocations cannot be stitched", degraded: true, repeated: true},
		{name: "two independent initiating services", degraded: true, dual: true, ordered: true, want: []fixtureEdge{dbPay, payAPI, searchAPI}},
		{name: "recovery after removing injected delay", degraded: true, recover: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			system := newSpanSystem(t, tt.dual, tt.repeated)
			sendFixtureRequests(t, system.api, 4)
			// A clock-shifted reference span must complete before the
			// reference cut even on fast hosts. No timing assumption is
			// made about how long baseline requests take.
			if tt.ordered && tt.offset > 0 {
				<-time.After(tt.offset)
			}
			refEnd := time.Now()
			if tt.ordered {
				system.paymentCache.Store(true)
				system.gatewayCache.Store(true)
			}
			if tt.degraded {
				system.dbDelay.Store(int64(65 * time.Millisecond))
			}
			if tt.dual {
				system.searchDelay.Store(int64(65 * time.Millisecond))
			}
			if tt.ordered {
				// Real, warmed cache hits preserve healthy observations until
				// expiration. Only the DB/probe origin is artificially delayed.
				// A Payment cache hit is observed after DB degraded; a Gateway
				// cache hit is observed after Payment's cache has expired.
				sendFixtureRequests(t, system.db, 2)
				sendFixtureRequests(t, system.payment, 1)
				system.paymentCache.Store(false)
				sendFixtureRequests(t, system.payment, 2)
				if tt.dual {
					sendFixtureRequests(t, system.search, 2)
				}
				sendFixtureRequests(t, system.api, 1)
				system.gatewayCache.Store(false)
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
			system.fixture.duplicate = tt.duplicate
			system.fixture.dropDB = tt.incomplete
			system.fixture.foreign = tt.foreign
			system.fixture.logicalNamespace = tt.logicalNamespace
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
			if tt.missing || tt.foreign || tt.logicalNamespace {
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
					if e.Kind == "trace_latency_observation" && len(want) > 0 {
						require.NotEmpty(t, e.Attributes["last_normal_at"])
						require.NotEmpty(t, e.Attributes["first_elevated_at"])
						require.NotNil(t, e.Baseline)
						require.NotNil(t, e.Value)
					}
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
			t.Logf("P0A_CASE scope=%q expected=%d baseline=%d actual=%d unsupported=0 baseline_ms=%.3f observation_ms=%.3f trace_query_ms=%.3f",
				tt.name, len(want), len(fixtureEdges(baseline)), len(actual), float64(baselineElapsed)/float64(time.Millisecond),
				float64(elapsed)/float64(time.Millisecond), report.RuntimeTraceEvidence.QueryDurationMS)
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

	provider, err := tracequery.NewJaeger(tracequery.Config{Endpoint: system.url, TrustDomain: fixtureTrustDomain,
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
