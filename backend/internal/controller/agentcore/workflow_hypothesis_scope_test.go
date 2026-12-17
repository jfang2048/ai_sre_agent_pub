package agent

import (
	"testing"
	"time"

	"github.com/jfang2048/ai_sre_agent_pub/internal/controller/ingest"
	"github.com/stretchr/testify/require"
)

func TestProcessHypothesisCannotBorrowHostOrNamesakeEvidence(t *testing.T) {
	h := []RCAHypothesis{{ID: "h-process-cpu-checkout", Title: "cpu scheduling contention in checkout", ProcessEntity: "checkout"}}
	assignEvidenceToHypotheses(h, []RCAEvidence{
		{ID: "looks-like-cpu", Kind: "log_snippet", Summary: "cpu scheduling contention in checkout"},
		{ID: "host", Kind: "metric_delta", Scope: "node", Entity: "node-a", MetricName: "node_cpu_percent"},
		{ID: "ev-process-cpu-checkout", Kind: "process_resource", Scope: "process", Entity: "not-checkout", MetricName: "node_process_cpu_percent", Value: 94},
	})
	require.Empty(t, h[0].EvidenceIDs)
	assignEvidenceToHypotheses(h, []RCAEvidence{
		{ID: "ev-process-cpu-checkout", Kind: "process_resource", Scope: "process", Entity: "checkout", MetricName: "node_process_cpu_percent", Value: 94},
	})
	require.Equal(t, []string{"ev-process-cpu-checkout"}, h[0].EvidenceIDs)
}

func TestDerivedHostMemorySlopeRemainsNodeScoped(t *testing.T) {
	require.Equal(t, "node", riskSignalProfiles()["memory_leak_rate"].scope)
}

func TestStorageAttributionRequiresFreshIndependentProcessObservations(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name   string
		mutate func(*workflowState, *ingest.ProcessResourceSample)
		want   bool
	}{
		{name: "corroborated process", want: true},
		{name: "network ratio is not IO pressure", mutate: func(s *workflowState, _ *ingest.ProcessResourceSample) {
			s.riskSignals[0].ID = "retransmit_ratio"
		}},
		{name: "no direct IO sample", mutate: func(_ *workflowState, p *ingest.ProcessResourceSample) { p.StorageIOBytesPerSecond = 0 }},
		{name: "stale process sample", mutate: func(_ *workflowState, p *ingest.ProcessResourceSample) {
			p.StorageIOObservedAt = now.Add(-6 * time.Minute)
		}},
		{name: "unscoped log", mutate: func(s *workflowState, _ *ingest.ProcessResourceSample) {
			s.logsData.StorageObservations[0].collector = "elsewhere"
		}},
		{name: "different process", mutate: func(s *workflowState, _ *ingest.ProcessResourceSample) {
			s.logsData.StorageObservations[0].process = "different"
		}},
		{name: "stale log", mutate: func(s *workflowState, _ *ingest.ProcessResourceSample) {
			s.logsData.StorageObservations[0].timestamp = now.Add(-6 * time.Minute)
		}},
		{name: "different PID", mutate: func(s *workflowState, _ *ingest.ProcessResourceSample) { s.logsData.StorageObservations[0].pid = "402" }},
		{name: "namesake ambiguity", mutate: func(s *workflowState, _ *ingest.ProcessResourceSample) {
			s.metricsData.Node.ProcessResources["second"] = &ingest.ProcessResourceSample{Name: "writer", PID: "402"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &ingest.ProcessResourceSample{Name: "writer", PID: "401", LastSeen: now,
				StorageIOObservedAt: now.Add(-time.Minute), StorageIOBytesPerSecond: 3200}
			s := &workflowState{collectorID: "node-a", now: now, window: 10 * time.Minute,
				riskSignals: []JointRiskSignal{{ID: "io_latency", Triggered: true, Severity: "high"}},
				metricsData: metricsToolData{Node: &ingest.NodeSnapshot{ProcessResources: map[string]*ingest.ProcessResourceSample{"first": p}}},
				logsData: logsToolData{StorageObservations: []storageLogObservation{
					{id: 7, collector: "node-a", process: "writer", pid: "401", timestamp: now.Add(-time.Minute)},
				}},
			}
			if tc.mutate != nil {
				tc.mutate(s, p)
			}
			h := processAttributedHypotheses(s)
			if !tc.want {
				require.Empty(t, h)
				return
			}
			require.Len(t, h, 1)
			require.Equal(t, "writer", h[0].ProcessEntity)
			e := processAttributionEvidence(s)
			require.Len(t, e, 2)
			require.Equal(t, "logindex:7", e[1].SourceReference)
			require.Equal(t, now.Add(-time.Minute), e[1].Timestamp)
			assignEvidenceToHypotheses(h, e)
			require.Equal(t, []string{e[0].ID, e[1].ID}, h[0].EvidenceIDs)
			s.evidence = e
			normalized := mapLegacyWorkflowEvidence(s)
			require.Equal(t, "logs", normalized[1].Category)
			require.Equal(t, "untrusted_text", normalized[1].Provenance.TrustClass)
			require.Equal(t, "log_index_entry", normalized[1].RawReferences[0].Kind)
		})
	}
}

func TestIsStorageWaitLog(t *testing.T) {
	require.True(t, isStorageWaitLog("elevated disk queue depth"))
	require.True(t, isStorageWaitLog("i/o timeout"))
	require.False(t, isStorageWaitLog("checkpoint completed"))
	require.False(t, isStorageWaitLog("timeout waiting for connection"))
}

func TestStorageReporterIsNotProcessAttribution(t *testing.T) {
	now := time.Now()
	s := &workflowState{
		now: now, window: 10 * time.Minute, collectorID: "node-a",
		riskSignals: []JointRiskSignal{{ID: "io_latency", Triggered: true, Severity: "high"}},
		hypotheses:  []RCAHypothesis{{Title: "storage io bottleneck", Confidence: 0.48, EvidenceIDs: []string{"io"}}},
		evidence:    []RCAEvidence{{ID: "io", Kind: "metric_delta", Scope: "node", Entity: "node-a", Timestamp: now, MetricName: "IO latency p99"}},
	}
	log := storageLogObservation{id: 34, collector: "node-a", process: "mysqld", timestamp: now}
	for _, other := range []storageLogObservation{
		{collector: "node-b", process: "mysqld", timestamp: now},
		{collector: "node-a", process: "mysqld", timestamp: now.Add(-6 * time.Minute)},
		{collector: "node-a", process: "untrusted text", timestamp: now},
	} {
		s.logsData.StorageObservations = []storageLogObservation{other}
		linkStorageReporter(s)
		require.Len(t, s.evidence, 1)
	}
	s.logsData.StorageObservations = []storageLogObservation{log, {collector: "node-a", process: "writer", timestamp: now}}
	linkStorageReporter(s)
	require.Len(t, s.evidence, 1)
	s.logsData.StorageObservations = []storageLogObservation{log}
	s.evidence[0].Entity = "node-b"
	linkStorageReporter(s)
	require.Len(t, s.evidence, 1, "another node's metric cannot corroborate the log")
	s.evidence[0].Entity = "node-a"
	linkStorageReporter(s)
	h := s.hypotheses[0]
	require.Equal(t, "storage io bottleneck reported by database mysqld", h.Title)
	require.Equal(t, 0.48, h.Confidence)
	require.Empty(t, h.ProcessEntity)
	require.Len(t, s.evidence, 2)
	require.Equal(t, []string{s.evidence[1].ID, "io"}, h.EvidenceIDs)
	record := mapLegacyWorkflowEvidence(s)[1]
	require.Equal(t, "untrusted_text", record.Provenance.TrustClass)
	require.Equal(t, "logindex:34", record.RawReferences[0].ID)
}
