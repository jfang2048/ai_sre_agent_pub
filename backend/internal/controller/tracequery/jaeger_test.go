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
	return Config{Endpoint: endpoint, Collectors: []CollectorBinding{{CollectorID: "node-1", Service: anchorFixture}}}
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
			_, err = j.Observe(context.Background(), anchorFixture, now.Add(-time.Minute), now)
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
			_, err := j.Observe(ctx, anchorFixture, now.Add(-time.Minute), now)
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
	_, err = j.Observe(context.Background(), anchorFixture, now.Add(-time.Minute), now)
	require.ErrorContains(t, err, "concurrency limit")
	cancel()
	for range 2 {
		require.Error(t, <-errs)
	}
	cfg.Timeout = 10 * time.Millisecond
	j, err = NewJaeger(cfg)
	require.NoError(t, err)
	start := time.Now()
	_, err = j.Observe(context.Background(), anchorFixture, now.Add(-time.Minute), now)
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
		got, err := j.Observe(context.Background(), anchorFixture, now.Add(-time.Minute), now)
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
