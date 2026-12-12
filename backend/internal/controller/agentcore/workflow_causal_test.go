package agent

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBuildCausalAnalysisRequiresScopedTimedDependencies(t *testing.T) {
	now := time.Date(2026, 12, 12, 1, 0, 0, 0, time.UTC)
	const db = "prod/data/postgres"
	const payments = "prod/shop/payment"
	const gateway = "prod/shop/api"
	const unrelated = "test/data/postgres"
	node := func(id, summary, evidenceID string, seconds int) TopologyNode {
		return TopologyNode{
			ID: id,
			Anomaly: &TopologyAnomaly{
				Onset: now.Add(time.Duration(seconds) * time.Second), Summary: summary, EvidenceID: evidenceID,
			},
		}
	}
	makeState := func() *workflowState {
		return &workflowState{
			now: now, window: time.Minute,
			incident: IncidentSynthesis{ImpactedScope: []string{"service/" + gateway}},
			topoData: topologyToolData{Snapshot: TopologySnapshot{
				Source: "test-telemetry",
				Nodes: []TopologyNode{
					node(db, "PostgreSQL disk I/O latency", "db-onset", -30),
					node(payments, "Payment connection pool exhaustion", "pay-onset", -20),
					node(gateway, "API Gateway timeouts", "api-onset", -10),
					node(unrelated, "Unrelated PostgreSQL slowdown", "test-onset", -40),
				},
				Edges: []TopologyEdge{
					{Source: payments, Target: db, Kind: "depends_on", EvidenceID: "pay-db", ObservedAt: now.Add(-18 * time.Second)},
					{Source: gateway, Target: payments, Kind: "calls", EvidenceID: "api-pay", ObservedAt: now.Add(-8 * time.Second)},
					{Source: gateway, Target: unrelated, Kind: "contains", EvidenceID: "unrelated"},
				},
			}},
		}
	}
	t.Run("dependency points from caller to provider but fault flows in reverse", func(t *testing.T) {
		analysis, evidence := buildCausalAnalysis(makeState(), nil)
		require.Equal(t, db, analysis.SuspectedRootCauseEntity)
		require.Equal(t, []string{"PostgreSQL disk I/O latency", "Payment connection pool exhaustion", "API Gateway timeouts"}, analysis.CausePath)
		require.Len(t, evidence, 5)
		for i, raw := range []string{"db-onset", "pay-db", "pay-onset", "api-pay", "api-onset"} {
			require.Equal(t, raw, evidence[i].SourceReference)
			require.Equal(t, evidence[i].ID, analysis.CauseEvidenceIDs[i])
			require.NotEqual(t, raw, evidence[i].ID)
		}
		blocked, _ := buildCausalAnalysis(makeState(), []RCAEvidence{{ID: evidence[4].ID}})
		require.Empty(t, blocked.CausePath)
	})
	t.Run("RCA report links exact evidence separately from its leading hypothesis", func(t *testing.T) {
		state := makeState()
		engine := &WorkflowEngine{cfg: DefaultWorkflowConfig()}
		state.engine = engine
		state.incident.Confidence = .8
		state.hypotheses = []RCAHypothesis{{ID: "cpu", Title: "CPU contention", Confidence: .8}}
		state.changeLinks = []RCAChangeLink{{ChangeID: "db-onset", Summary: "legacy evidence with same source ID"}}
		ctx := context.Background()
		require.NoError(t, engine.stepCollectEvidence(ctx, state))
		require.NoError(t, engine.stepFinalizeRCA(ctx, state))
		payload, err := json.Marshal(state.rca)
		require.NoError(t, err)
		var report RCAWorkflowReport
		require.NoError(t, json.Unmarshal(payload, &report))
		require.Equal(t, "CPU contention", report.SuspectedRootCauseEntity)
		require.Equal(t, db, report.CausalPathRootEntity)
		require.Len(t, report.CausalPathEvidenceIDs, 5)
		for i, raw := range []string{"db-onset", "pay-db", "pay-onset", "api-pay", "api-onset"} {
			matches := 0
			for _, record := range report.NormalizedEvidence {
				if record.ID == report.CausalPathEvidenceIDs[i] {
					matches++
					require.Equal(t, "topology", record.Category)
					require.Len(t, record.RawReferences, 1)
					require.Equal(t, raw, record.RawReferences[0].ID)
				}
			}
			require.Equal(t, 1, matches)
		}
	})
	for name, modify := range map[string]func(*workflowState){
		"only co-occurrence and containment": func(s *workflowState) { s.topoData.Snapshot.Edges = s.topoData.Snapshot.Edges[2:] },
		"reversed onset":                     func(s *workflowState) { s.topoData.Snapshot.Nodes[2].Anomaly.Onset = now.Add(-50 * time.Second) },
		"missing dependency evidence":        func(s *workflowState) { s.topoData.Snapshot.Edges[1].EvidenceID = "" },
		"stale dependency":                   func(s *workflowState) { s.topoData.Snapshot.Edges[1].ObservedAt = now.Add(-2 * time.Minute) },
		"duplicate dependency evidence":      func(s *workflowState) { s.topoData.Snapshot.Edges[1].EvidenceID = "db-onset" },
		"out-of-window onset":                func(s *workflowState) { s.topoData.Snapshot.Nodes[2].Anomaly.Onset = now.Add(time.Second) },
		"unrelated incident":                 func(s *workflowState) { s.incident.ImpactedScope = []string{"service/" + unrelated} },
	} {
		t.Run(name, func(t *testing.T) {
			state := makeState()
			modify(state)
			analysis, evidence := buildCausalAnalysis(state, nil)
			require.Empty(t, analysis.CausePath)
			require.Empty(t, evidence)
		})
	}
}
