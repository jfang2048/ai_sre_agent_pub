package controller

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	agentcore "github.com/jfang2048/ai_sre_agent_pub/internal/controller/agentcore"
	"github.com/jfang2048/ai_sre_agent_pub/internal/controller/tracequery"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestControllerRuntimeTraceEvidenceThroughFullRCAWorkflow(t *testing.T) {
	var queries atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries.Add(1)
		if r.URL.Path != "/api/v3/traces" || r.URL.Query().Get("query.serviceName") != "gateway" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = fmt.Fprint(w, `{"result":{}}`)
	}))
	defer backend.Close()
	cfg := DefaultConfig()
	cfg.Agent.Enabled = true
	cfg.Agent.LLMEnabled = false
	cfg.Deployment.DataRoot = t.TempDir()
	cfg.RuntimeTraces = tracequery.Config{
		Endpoint: backend.URL, TrustDomain: "isolated-lab", Collectors: []tracequery.CollectorBinding{
			{CollectorID: "collector-gateway", Service: tracequery.Service{Cluster: "prod", Namespace: "shop", Name: "gateway"}},
		},
	}
	c, err := newTestController(t, cfg, zap.NewNop())
	require.NoError(t, err)
	seedWorkflowTelemetry(t, c.ingestStore, c.logIndex, "collector-gateway")
	report, err := c.agentWorkflow.BuildRCAWorkflow(context.Background(), agentcore.WorkflowRequest{
		CollectorID: "collector-gateway", Window: 30 * time.Minute, Trigger: "isolated trace integration",
	})
	require.NoError(t, err)
	require.NotNil(t, report.RuntimeTraceEvidence)
	require.Equal(t, "insufficient_evidence", report.RuntimeTraceEvidence.Status)
	require.Empty(t, report.CausalPath)
	require.Equal(t, int32(2), queries.Load())
}
