package agent

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRCAEvidenceUsesGPUOriginalSampleTime(t *testing.T) {
	now := time.Now().UTC()
	sampledAt := now.Add(-45 * time.Second)
	metric := "node_gpu_utilization_sm_avg_percent"
	for _, tc := range []struct {
		name    string
		fresh   bool
		sampled time.Time
		want    bool
	}{
		{name: "fresh source sample", fresh: true, sampled: sampledAt, want: true},
		{name: "stale source sample", fresh: false, sampled: sampledAt},
		{name: "fresh flag without source time", fresh: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := &WorkflowEngine{cfg: DefaultWorkflowConfig()}
			state := &workflowState{
				engine:      engine,
				collectorID: "collector-gpu",
				now:         now,
				gpu: gpuToolData{
					Fresh:            tc.fresh,
					Metrics:          map[string]float64{metric: 95},
					MetricObservedAt: map[string]time.Time{metric: tc.sampled},
				},
			}
			require.NoError(t, engine.stepCollectEvidence(context.Background(), state))
			gpuEvidence := make([]RCAEvidence, 0)
			for _, item := range state.evidence {
				if item.Kind == "gpu_metric" {
					gpuEvidence = append(gpuEvidence, item)
				}
			}
			if !tc.want {
				require.Empty(t, gpuEvidence)
				return
			}
			require.Len(t, gpuEvidence, 1)
			require.Equal(t, sampledAt, gpuEvidence[0].Timestamp)
			require.NotEqual(t, now, gpuEvidence[0].Timestamp)
		})
	}
}
