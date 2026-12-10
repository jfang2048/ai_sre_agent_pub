package ingest

import (
	"path/filepath"
	"testing"
	"time"

	telemetryv1 "github.com/jfang2048/ai_sre_agent_pub/pkg/telemetry/v1"
	"github.com/stretchr/testify/require"
)

func TestMetricHistoryRejectsGPUWithoutCurrentSourceTime(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	cases := []struct {
		name    string
		metrics func(time.Time) []*telemetryv1.Metric
	}{
		{
			name: "stale sample",
			metrics: func(at time.Time) []*telemetryv1.Metric {
				return []*telemetryv1.Metric{{Name: "node_gpu_utilization_sm_avg_percent", Value: 95, TimestampUnixNano: base.Add(-10 * time.Minute).UnixNano()}}
			},
		},
		{
			name: "missing source time",
			metrics: func(at time.Time) []*telemetryv1.Metric {
				return []*telemetryv1.Metric{{Name: "node_gpu_utilization_sm_avg_percent", Value: 95}}
			},
		},
		{
			name: "future sample",
			metrics: func(at time.Time) []*telemetryv1.Metric {
				return []*telemetryv1.Metric{{Name: "node_gpu_utilization_sm_avg_percent", Value: 95, TimestampUnixNano: at.Add(2 * time.Minute).UnixNano()}}
			},
		},
		{
			name: "mixed duplicate sources",
			metrics: func(at time.Time) []*telemetryv1.Metric {
				return []*telemetryv1.Metric{
					{Name: "node_gpu_utilization_sm_avg_percent", Value: 90, TimestampUnixNano: at.UnixNano()},
					{Name: "node_gpu_utilization_sm_avg_percent", Value: 95, TimestampUnixNano: base.Add(-10 * time.Minute).UnixNano()},
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := NewMemoryStore()
			for i := 0; i < 4; i++ {
				at := base.Add(time.Duration(i) * time.Minute)
				metrics := append(tc.metrics(at), &telemetryv1.Metric{Name: "node_cpu_usage_percent", Value: float64(30 + i)})
				store.StoreBatchMeta("gpu-1", &telemetryv1.TelemetryBatch{WallTimeUnixNano: at.UnixNano()}, at)
				store.StoreMetrics("gpu-1", metrics, at)
			}
			history := store.MetricHistory("gpu-1", time.Time{}, 10)
			require.Len(t, history, 4)
			for _, point := range history {
				require.Contains(t, point.Metrics, "node_cpu_usage_percent", "non-GPU history must survive")
				require.NotContains(t, point.Metrics, "node_gpu_utilization_sm_avg_percent", "bad GPU samples cannot form a trend")
			}
		})
	}
}

func TestMetricHistoryAcceptsGPUWithValidSourceTimeIncludingDelayedBatch(t *testing.T) {
	store := NewMemoryStore()
	collectedAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	receivedAt := collectedAt.Add(time.Hour)
	store.StoreBatchMeta("gpu-1", &telemetryv1.TelemetryBatch{WallTimeUnixNano: collectedAt.UnixNano()}, receivedAt)
	store.StoreMetrics("gpu-1", []*telemetryv1.Metric{
		{Name: "node_gpu_utilization_sm_avg_percent", Value: 94, TimestampUnixNano: collectedAt.Add(-time.Minute).UnixNano()},
		{Name: "node_gpu_utilization_sm_avg_percent", Value: 96, TimestampUnixNano: collectedAt.UnixNano()},
		{Name: "node_cpu_usage_percent", Value: 50},
	}, receivedAt)
	history := store.MetricHistory("gpu-1", time.Time{}, 10)
	require.Len(t, history, 1)
	require.Equal(t, collectedAt, history[0].Timestamp)
	require.Equal(t, 96.0, history[0].Metrics["node_gpu_utilization_sm_avg_percent"])
	require.Equal(t, 50.0, history[0].Metrics["node_cpu_usage_percent"])
}

func TestHistoricalBatchGPUHistoryUsesSourceTimeRelativeToCollection(t *testing.T) {
	store := NewMemoryStore()
	collectedAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	receivedAt := time.Now().UTC()
	store.StoreHistoricalBatch("gpu-valid", &telemetryv1.TelemetryBatch{
		WallTimeUnixNano: collectedAt.UnixNano(),
		Metrics: []*telemetryv1.Metric{
			{Name: "node_gpu_memory_used_percent", Value: 91, TimestampUnixNano: collectedAt.UnixNano()},
			{Name: "node_cpu_usage_percent", Value: 60},
		},
	}, receivedAt)
	valid := store.MetricHistory("gpu-valid", time.Time{}, 10)
	require.Len(t, valid, 1)
	require.Equal(t, 91.0, valid[0].Metrics["node_gpu_memory_used_percent"])
	require.Equal(t, collectedAt, valid[0].Timestamp)

	store.StoreHistoricalBatch("gpu-invalid", &telemetryv1.TelemetryBatch{
		WallTimeUnixNano: collectedAt.UnixNano(),
		Metrics: []*telemetryv1.Metric{
			{Name: "node_gpu_memory_used_percent", Value: 95, TimestampUnixNano: collectedAt.UnixNano()},
			{Name: "node_gpu_memory_used_percent", Value: 96},
			{Name: "node_cpu_usage_percent", Value: 61},
		},
	}, receivedAt)
	invalid := store.MetricHistory("gpu-invalid", time.Time{}, 10)
	require.Len(t, invalid, 1)
	require.NotContains(t, invalid[0].Metrics, "node_gpu_memory_used_percent")
	require.Equal(t, 61.0, invalid[0].Metrics["node_cpu_usage_percent"])
}

func TestCurrentGPUProcessesAreSourceTimedAndClearedByNextBatch(t *testing.T) {
	store := NewMemoryStore()
	now := time.Now().UTC().Truncate(time.Second)
	labels := []*telemetryv1.Label{{Key: "pid", Value: "42"}, {Key: "process", Value: "trainer"}}
	store.StoreBatchMeta("gpu-1", &telemetryv1.TelemetryBatch{WallTimeUnixNano: now.UnixNano()}, now)
	store.StoreMetrics("gpu-1", []*telemetryv1.Metric{
		{Name: "node_gpu_utilization_sm_avg_percent", Value: 95, TimestampUnixNano: now.UnixNano()},
		{Name: "node_gpu_process_memory_mib", Value: 1024, TimestampUnixNano: now.UnixNano(), Labels: labels},
	}, now)
	snapshot := store.Node("gpu-1")
	require.Equal(t, []string{"trainer"}, snapshot.CurrentGPUProcesses)
	snapshot.CurrentGPUProcesses[0] = "mutated"
	require.Equal(t, []string{"trainer"}, store.Node("gpu-1").CurrentGPUProcesses, "snapshot must not share a mutable process slice")

	next := now.Add(time.Minute)
	store.StoreBatchMeta("gpu-1", &telemetryv1.TelemetryBatch{WallTimeUnixNano: next.UnixNano()}, next)
	store.StoreMetrics("gpu-1", []*telemetryv1.Metric{
		{Name: "node_gpu_utilization_sm_avg_percent", Value: 10, TimestampUnixNano: next.UnixNano()},
	}, next)
	snapshot = store.Node("gpu-1")
	require.Empty(t, snapshot.CurrentGPUProcesses, "old process cannot remain attributed to a new idle batch")
	require.Contains(t, snapshot.ProcessResources, "pid|42", "historical process totals remain available for other analysis")

	third := next.Add(2 * time.Minute)
	store.StoreBatchMeta("gpu-1", &telemetryv1.TelemetryBatch{WallTimeUnixNano: third.UnixNano()}, third)
	store.StoreMetrics("gpu-1", []*telemetryv1.Metric{
		{Name: "node_gpu_utilization_sm_avg_percent", Value: 92, TimestampUnixNano: third.UnixNano()},
		{Name: "node_gpu_process_memory_mib", Value: 1024, TimestampUnixNano: now.UnixNano(), Labels: labels},
	}, third)
	require.Empty(t, store.Node("gpu-1").CurrentGPUProcesses, "stale process source time cannot create current attribution")
}

func TestCurrentGPUProcessesPersistWithNodeSnapshot(t *testing.T) {
	cfg := DefaultStoreConfig()
	cfg.Persistence.Enabled = true
	cfg.Persistence.Path = filepath.Join(t.TempDir(), "gpu-ingest.db")
	now := time.Now().UTC().Truncate(time.Second)
	store := NewMemoryStoreWithConfig(cfg, nil)
	store.StartPersistence()
	store.StoreMetrics("gpu-1", []*telemetryv1.Metric{{
		Name: "node_gpu_process_memory_mib", Value: 512, TimestampUnixNano: now.UnixNano(),
		Labels: []*telemetryv1.Label{{Key: "pid", Value: "7"}, {Key: "process", Value: "infer"}},
	}}, now)
	require.NoError(t, store.Close())
	reloaded := NewMemoryStoreWithConfig(cfg, nil)
	reloaded.StartPersistence()
	defer func() { _ = reloaded.Close() }()
	require.Equal(t, []string{"infer"}, reloaded.Node("gpu-1").CurrentGPUProcesses)
}
