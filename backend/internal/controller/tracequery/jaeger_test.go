package tracequery

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var anchorFixture = Service{"production", "shop", "gateway"}

func testConfig(endpoint string) Config {
	return Config{Endpoint: endpoint, TrustDomain: "test-domain", Collectors: []CollectorBinding{{CollectorID: "node-1", Service: anchorFixture}}}
}

func TestJaegerBoundsAndHTTPFailures(t *testing.T) {
	var forbidden atomic.Int32
	dst := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		forbidden.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer dst.Close()
	for _, tt := range []struct {
		name, reason string
		responder    http.HandlerFunc
	}{
		{"redirect refused", "302", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, dst.URL, http.StatusFound)
		}},
		{"body cap", "byte limit", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, strings.Repeat("x", maxResponse+1))
		}},
		{"complexity cap", "complexity limit", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, `{"ignored":[`+strings.Repeat("0,", maxJSONTokens)+`0]}`)
		}},
		{"in-stream error", "response envelope", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, "{\"result\":{}}\n{\"error\":{\"message\":\"backend failure\"}}\n")
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(tt.responder)
			defer server.Close()
			j, err := NewJaeger(testConfig(server.URL))
			require.NoError(t, err)
			now := time.Now()
			_, err = j.Observe(context.Background(), Request{CollectorID: "node-1", Start: now.Add(-time.Minute), End: now, MaxResults: 64})
			require.ErrorContains(t, err, tt.reason)
		})
	}
	require.Zero(t, forbidden.Load(), "do not contact a redirect target")
}

func TestJaegerDeadlineAndNoQueuedQueries(t *testing.T) {
	entered := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer server.Close()
	cfg := testConfig(server.URL)
	cfg.Timeout = time.Second
	j, err := NewJaeger(cfg)
	require.NoError(t, err)
	now := time.Now()
	errs := make(chan error, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for range 2 {
		go func() {
			_, err := j.Observe(ctx, Request{CollectorID: "node-1", Start: now.Add(-time.Minute), End: now, MaxResults: 64})
			errs <- err
		}()
	}
	for range 2 {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("configured queries did not reach isolated server")
		}
	}
	_, err = j.Observe(context.Background(), Request{CollectorID: "node-1", Start: now.Add(-time.Minute), End: now, MaxResults: 64})
	require.ErrorContains(t, err, "concurrency limit")
	cancel()
	for range 2 {
		require.Error(t, <-errs)
	}
	cfg.Timeout = 10 * time.Millisecond
	j, err = NewJaeger(cfg)
	require.NoError(t, err)
	start := time.Now()
	_, err = j.Observe(context.Background(), Request{CollectorID: "node-1", Start: now.Add(-time.Minute), End: now, MaxResults: 64})
	require.Error(t, err)
	require.Less(t, time.Since(start), time.Second)
}

func TestJaegerConfigurationFailsClosed(t *testing.T) {
	j, err := NewJaeger(Config{})
	require.NoError(t, err)
	require.Nil(t, j)
	for _, endpoint := range []string{"ftp://localhost", "https://abc:abc@query", "https://query/?url=host", "https://query/#other"} {
		_, err := NewJaeger(testConfig(endpoint))
		require.Error(t, err)
	}
	cfg := testConfig("https://query.example")
	cfg.Collectors = append(cfg.Collectors, cfg.Collectors[0])
	_, err = NewJaeger(cfg)
	require.ErrorContains(t, err, "duplicate")
	cfg.Collectors = cfg.Collectors[:1]
	cfg.Collectors[0].Service = Service{"wrong/cluster", "shop", "gateway"}
	_, err = NewJaeger(cfg)
	require.Error(t, err)
}

func TestJaegerDistinguishesEmptyTraceSearchFromMissingRoute(t *testing.T) {
	now := time.Now()
	for _, tt := range []struct {
		body  string
		empty bool
	}{
		{`{"error":{"httpCode":404,"message":"No traces found"}}`, true},
		{"404 page not found", false},
		{`{"error":{"httpCode":404,"message":"wrong API route"}}`, false},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, tt.body, http.StatusNotFound)
		}))
		j, err := NewJaeger(testConfig(server.URL))
		require.NoError(t, err)
		got, err := j.Observe(context.Background(), Request{CollectorID: "node-1", Start: now.Add(-time.Minute), End: now, MaxResults: 64})
		server.Close()
		if tt.empty {
			require.NoError(t, err)
			require.Equal(t, "insufficient_evidence", got.Status)
			require.Empty(t, got.Dependencies)
		} else {
			require.ErrorContains(t, err, "404")
		}
	}
}

func TestJaegerDetectsWireSaturationBeforeFiltering(t *testing.T) {
	now := time.Now().UTC()
	body := fmt.Sprintf(`{"result":{"resourceSpans":[
		{"resource":{"attributes":[
			{"key":"service.name","value":{"stringValue":"gateway"}},
			{"key":"sre.deployment.scope","value":{"stringValue":"other-tenant"}},
			{"key":"k8s.cluster.name","value":{"stringValue":"production"}},
			{"key":"k8s.namespace.name","value":{"stringValue":"shop"}}]},
		"scopeSpans":[{"spans":[{"traceId":"00000000000000000000000000000001","spanId":"0000000000000001","kind":2,
			"startTimeUnixNano":"%d","endTimeUnixNano":"%d"}]}]}]}}`, now.Add(-time.Second).UnixNano(), now.UnixNano())
	got, err := decodeTraces([]byte(body), "test-domain", anchorFixture, now.Add(-time.Minute), now, 0, 1)
	require.NoError(t, err)
	require.Empty(t, got.traces, "response is outside the deployment domain")
	require.True(t, got.saturated, "wire limit hit even after scope removes every trace")
}

func TestJaegerInvalidInstanceCannotBypassWireLimit(t *testing.T) {
	now := time.Now().UTC()
	for _, instance := range []string{strings.Repeat("x", 129), "   "} {
		body := fmt.Sprintf(`{"result":{"resourceSpans":[
			{"resource":{"attributes":[
				{"key":"service.name","value":{"stringValue":"gateway"}},
				{"key":"service.instance.id","value":{"stringValue":%q}},
				{"key":"sre.deployment.scope","value":{"stringValue":"test-domain"}},
				{"key":"k8s.cluster.name","value":{"stringValue":"production"}},
				{"key":"k8s.namespace.name","value":{"stringValue":"shop"}}]},
			"scopeSpans":[{"spans":[
				{"traceId":"00000000000000000000000000000001","spanId":"0000000000000001","kind":2,
				 "startTimeUnixNano":"%d","endTimeUnixNano":"%d"},
				{"traceId":"00000000000000000000000000000002","spanId":"0000000000000002","kind":2,
				 "startTimeUnixNano":"%d","endTimeUnixNano":"%d"}
			]}]}]}}`, instance, now.Add(-time.Second).UnixNano(), now.UnixNano(), now.Add(-time.Second).UnixNano(), now.UnixNano())
		got, err := decodeTraces([]byte(body), "test-domain", anchorFixture, now.Add(-time.Minute), now, 0, 2)
		require.NoError(t, err)
		require.True(t, got.saturated)
		require.Len(t, got.traces, 2)
		for _, tr := range got.traces {
			for _, s := range tr {
				require.Empty(t, s.instance, "invalid replica IDs must not qualify onset samples")
			}
		}
	}
}

func TestWaitPairRequiresLocalSynchronousAncestry(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		name, wrapperInstance, clientInstance string
		wrapperKind                           int
		want                                  bool
	}{
		{"local internal wrapper", "a", "a", 1, true},
		{"different client replica", "a", "b", 1, false},
		{"different wrapper replica", "b", "a", 1, false},
		{"different server replica", "b", "b", 1, false},
		{"producer", "a", "a", 4, false},
		{"consumer", "a", "a", 5, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			makeSpan := func(id, parent, instance string, kind int) span {
				return span{ref: SpanRef{"trace", id}, parent: parent, service: anchorFixture,
					instance: instance, kind: kind, start: now.Add(-time.Second), end: now}
			}
			callee := makeSpan("callee", "client", "c", 2)
			callee.service.Name = "payment"
			tr := trace{
				"server":  makeSpan("server", "", "a", 2),
				"wrapper": makeSpan("wrapper", "server", tc.wrapperInstance, tc.wrapperKind),
				"client":  makeSpan("client", "wrapper", tc.clientInstance, 3),
				"callee":  callee,
			}
			require.Equal(t, tc.want, len(pairedCalls(tr, 0)) == 1)
			require.Equal(t, tc.want, localDurations(tr)[tr["server"].ref] == 0)
		})
	}
}

func TestWaitPairRequiresOneFeasibleClockOffset(t *testing.T) {
	const skew = 100 * time.Millisecond
	start := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	end := start.Add(100 * time.Millisecond)
	tr := trace{
		"caller": {ref: SpanRef{"trace", "caller"}, service: anchorFixture, instance: "a", kind: 2, start: start, end: end},
		"client": {ref: SpanRef{"trace", "client"}, service: anchorFixture, instance: "a", kind: 3, parent: "caller", start: start, end: end},
	}
	require.Empty(t, pairedCalls(tr, skew), "a database CLIENT alone cannot identify a receiving service")

	server := span{ref: SpanRef{"trace", "server"}, service: Service{"production", "shop", "storage"},
		instance: "b", kind: 2, parent: "client", start: start.Add(skew), end: end.Add(skew)}
	tr["server"] = server
	require.Len(t, pairedCalls(tr, skew), 1, "one offset can align the full SERVER with the CLIENT")

	server.start = start.Add(-skew)
	tr["server"] = server
	require.Empty(t, pairedCalls(tr, skew), "opposite offsets at the two endpoints cannot explain a longer SERVER")
}
