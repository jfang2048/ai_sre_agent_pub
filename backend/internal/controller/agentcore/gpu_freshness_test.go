package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jfang2048/ai_sre_agent_pub/internal/controller/ingest"
	telemetryv1 "github.com/jfang2048/ai_sre_agent_pub/pkg/telemetry/v1"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestGPUQueryRequiresFreshSourceSampleTime(t *testing.T) {
	now := time.Now().UTC()
	old := now.Add(-10 * time.Minute)
	cases := []struct {
		name        string
		metrics     []*telemetryv1.Metric
		wantFresh   bool
		wantSummary string
		wantTime    time.Time
	}{
		{
			name: "fresh source sample",
			metrics: []*telemetryv1.Metric{
				{Name: "node_gpu_utilization_sm_avg_percent", Value: 95, TimestampUnixNano: now.UnixNano()},
				{Name: "node_gpu_memory_used_percent", Value: 91, TimestampUnixNano: now.UnixNano()},
			},
			wantFresh: true,
			wantTime:  now,
		},
		{
			name: "old source sample with fresh receipt",
			metrics: []*telemetryv1.Metric{
				{Name: "node_gpu_utilization_sm_avg_percent", Value: 95, TimestampUnixNano: old.UnixNano()},
			},
			wantSummary: "stale",
			wantTime:    old,
		},
		{
			name: "old memory sample invalidates fresh utilization",
			metrics: []*telemetryv1.Metric{
				{Name: "node_gpu_utilization_sm_avg_percent", Value: 95, TimestampUnixNano: now.UnixNano()},
				{Name: "node_gpu_memory_used_percent", Value: 91, TimestampUnixNano: old.UnixNano()},
			},
			wantSummary: "stale",
			wantTime:    old,
		},
		{
			name: "missing source timestamp",
			metrics: []*telemetryv1.Metric{
				{Name: "node_gpu_utilization_sm_avg_percent", Value: 95},
			},
			wantSummary: "missing",
		},
		{
			name: "one old duplicate invalidates current flat value",
			metrics: []*telemetryv1.Metric{
				{Name: "node_gpu_utilization_sm_avg_percent", Value: 95, TimestampUnixNano: old.UnixNano()},
				{Name: "node_gpu_utilization_sm_avg_percent", Value: 95, TimestampUnixNano: now.UnixNano()},
			},
			wantSummary: "stale",
			wantTime:    old,
		},
		{
			name: "one missing duplicate invalidates current flat value",
			metrics: []*telemetryv1.Metric{
				{Name: "node_gpu_utilization_sm_avg_percent", Value: 95},
				{Name: "node_gpu_utilization_sm_avg_percent", Value: 95, TimestampUnixNano: now.UnixNano()},
			},
			wantSummary: "missing",
		},
		{
			name: "source timestamp too far in future",
			metrics: []*telemetryv1.Metric{
				{Name: "node_gpu_utilization_sm_avg_percent", Value: 95, TimestampUnixNano: now.Add(2 * time.Minute).UnixNano()},
			},
			wantSummary: "future",
			wantTime:    now.Add(2 * time.Minute),
		},
		{
			name: "future duplicate cannot hide behind current source time",
			metrics: []*telemetryv1.Metric{
				{Name: "node_gpu_utilization_sm_avg_percent", Value: 95, TimestampUnixNano: now.UnixNano()},
				{Name: "node_gpu_utilization_sm_avg_percent", Value: 96, TimestampUnixNano: now.Add(2 * time.Minute).UnixNano()},
			},
			wantSummary: "future",
			wantTime:    now,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := ingest.NewMemoryStore()
			store.UpsertCollector(&telemetryv1.CollectorInfo{CollectorId: "collector-gpu"}, now)
			store.StoreMetrics("collector-gpu", tc.metrics, now)
			result, err := (&gpuQueryTool{store: store, maxAge: time.Minute}).Run(context.Background(), workflowToolRequest{CollectorID: "collector-gpu"})
			require.NoError(t, err)
			data := result.Data.(gpuToolData)
			require.Equal(t, tc.wantFresh, data.Fresh)
			require.Equal(t, tc.wantFresh, data.Available)
			require.True(t, tc.wantTime.Equal(data.ObservedAt), "observed time must come from the source sample")
			require.Contains(t, data.MetricObservedAt, "node_gpu_utilization_sm_avg_percent")
			if tc.wantFresh {
				require.Equal(t, 95.0, data.Metrics["node_gpu_utilization_sm_avg_percent"])
				require.Equal(t, "gpu compute and memory saturation", data.Bottleneck)
			} else {
				require.Empty(t, data.Metrics, "untrusted values must not reach RCA")
				require.Empty(t, data.TopProcesses)
				require.Empty(t, data.Bottleneck)
				require.True(t, strings.Contains(data.Summary, tc.wantSummary), "reason should explain why telemetry is unavailable: %s", data.Summary)
			}
		})
	}
}

func TestWorkflowGPUUsesConfiguredTelemetryAge(t *testing.T) {
	now := time.Now().UTC()
	store := ingest.NewMemoryStore()
	store.StoreMetrics("collector-gpu", []*telemetryv1.Metric{{
		Name: "node_gpu_utilization_sm_avg_percent", Value: 95, TimestampUnixNano: now.Add(-45 * time.Second).UnixNano(),
	}}, now)
	cfg := DefaultWorkflowConfig()
	cfg.MaxTelemetryAge = 10 * time.Second
	engine := NewWorkflowEngineFromConfig(cfg, store, nil, nil, zap.NewNop())
	tool, ok := engine.tools.tools[ToolGPU].(*gpuQueryTool)
	require.True(t, ok)
	result, err := tool.Run(context.Background(), workflowToolRequest{CollectorID: "collector-gpu"})
	require.NoError(t, err)
	data := result.Data.(gpuToolData)
	require.False(t, data.Fresh)
	require.Contains(t, data.Summary, "stale")
}
