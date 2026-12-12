package agent

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRankFinalHypothesesUsesSpecificRunbookToBreakCloseTie(t *testing.T) {
	state := &workflowState{
		incident: IncidentSynthesis{CandidateRootCauseCluster: "storage or IO bottleneck"},
		hypotheses: []RCAHypothesis{
			{ID: "cpu", Title: "cpu scheduling contention", Confidence: 0.741},
			{ID: "distributed", Title: "distributed resource contention", Confidence: 0.741},
			{ID: "memory", Title: "memory pressure and reclaim", Confidence: 0.721},
			{ID: "storage", Title: "storage io bottleneck", Confidence: 0.721},
		},
		retrievedRunbooks: []RetrievedDocumentEvidence{
			{
				DocID:        "memory-pressure",
				EvidenceID:   "ev-memory-runbook",
				Title:        "Memory Pressure Runbook",
				Summary:      "sustained RSS growth with reclaim pressure",
				LikelyCauses: []string{"memory leak", "unbounded cache growth"},
			},
			// A duplicate chunk from the same document must not stack weight.
			{
				DocID:        "memory-pressure",
				EvidenceID:   "ev-memory-runbook-duplicate",
				Title:        "Memory Pressure Runbook",
				LikelyCauses: []string{"memory leak with reclaim pressure"},
			},
		},
	}

	rankFinalHypotheses(state)

	require.Equal(t, "memory", state.hypotheses[0].ID)
	require.InDelta(t, 0.801, state.hypotheses[0].Confidence, 0.000001)
	require.Contains(t, state.hypotheses[0].EvidenceIDs, "ev-memory-runbook")
	require.NotContains(t, state.hypotheses[0].EvidenceIDs, "ev-memory-runbook-duplicate")
}

func TestRankFinalHypothesesCombinesIncidentClusterAndRunbook(t *testing.T) {
	state := &workflowState{
		incident: IncidentSynthesis{CandidateRootCauseCluster: "storage or IO bottleneck"},
		hypotheses: []RCAHypothesis{
			{ID: "distributed", Title: "distributed resource contention", Confidence: 0.741},
			{ID: "errors", Title: "service-level error burst", Confidence: 0.741},
			{ID: "storage", Title: "storage io bottleneck", Confidence: 0.721},
		},
		retrievedRunbooks: []RetrievedDocumentEvidence{{
			DocID:      "disk-latency",
			EvidenceID: "ev-disk-runbook",
			Title:      "Disk Latency Runbook",
			Summary:    "rising disk latency and queue depth indicate a storage bottleneck",
		}},
	}

	rankFinalHypotheses(state)

	require.Equal(t, "storage", state.hypotheses[0].ID)
	require.InDelta(t, 0.841, state.hypotheses[0].Confidence, 0.000001)
}

func TestRankFinalHypothesesIgnoresWeakRetrievalOverlap(t *testing.T) {
	state := &workflowState{
		hypotheses: []RCAHypothesis{
			{ID: "cpu", Title: "cpu scheduling contention", Confidence: 0.7},
			{ID: "storage", Title: "storage io bottleneck", Confidence: 0.6},
		},
		retrievedRunbooks: []RetrievedDocumentEvidence{{
			DocID:   "generic",
			Title:   "Generic pressure guide",
			Summary: "check contention before making a change",
		}},
	}

	rankFinalHypotheses(state)

	require.Equal(t, "cpu", state.hypotheses[0].ID)
	require.InDelta(t, 0.7, state.hypotheses[0].Confidence, 0.000001)
	require.InDelta(t, 0.6, state.hypotheses[1].Confidence, 0.000001)
}

func TestFinalAlternativesRequireLiveEvidenceInsteadOfRetrievalOrContradictions(t *testing.T) {
	state := &workflowState{
		hypotheses: []RCAHypothesis{
			{ID: "leading", Title: "memory pressure"},
			{ID: "docs-only", EvidenceIDs: []string{"book", "missing"}},
			{ID: "change-only", EvidenceIDs: []string{"rollout"}},
			{ID: "disconfirmed", EvidenceIDs: []string{"cpu"}, ContradictingEvidenceIDs: []string{"cpu"}},
			{ID: "distinct", EvidenceIDs: []string{"process"}},
		},
		evidence: []RCAEvidence{
			{ID: "book", Kind: "knowledge_retrieval"},
			{ID: "rollout", Kind: "change_event"},
			{ID: "cpu", Kind: "metric_delta"},
			{ID: "process", Kind: "process_resource"},
		},
	}
	retainSupportedAlternatives(state)
	require.Len(t, state.hypotheses, 2)
	require.Equal(t, "leading", state.hypotheses[0].ID)
	require.Equal(t, "distinct", state.hypotheses[1].ID)
}

func TestAssignEvidenceDoesNotReadContentionAsIO(t *testing.T) {
	hypotheses := []RCAHypothesis{{Title: "CPU scheduling contention"}, {Title: "storage I/O contention"}}
	assignEvidenceToHypotheses(hypotheses, []RCAEvidence{
		{ID: "disk", Kind: "metric_delta", MetricName: "node_disk_io_latency"},
	})
	require.Empty(t, hypotheses[0].EvidenceIDs)
	require.Equal(t, []string{"disk"}, hypotheses[1].EvidenceIDs)
}

func TestDeduplicateCandidateMechanismOnlyWithCoveredObservations(t *testing.T) {
	state := &workflowState{
		hypotheses: []RCAHypothesis{
			{ID: "lead", Title: "CPU scheduling contention", EvidenceIDs: []string{"cpu-host"}},
			{ID: "dup", Title: "cpu or scheduler contention", EvidenceIDs: []string{"cpu-host", "runbook"}},
			{ID: "oth", Title: "cpu or scheduler contention", EvidenceIDs: []string{"cpu-other-host"}},
			{ID: "contradicted", Title: "cpu or scheduler contention", EvidenceIDs: []string{"cpu-host"}, ContradictingEvidenceIDs: []string{"counter"}},
			{ID: "proc1", Title: "CPU scheduling contention in checkout", EvidenceIDs: []string{"proc-1"}},
			{ID: "proc2", Title: "CPU scheduling contention in payment", EvidenceIDs: []string{"proc-2"}},
		},
		evidence: []RCAEvidence{
			{ID: "cpu-host", Kind: "metric_delta"}, {ID: "runbook", Kind: "knowledge_retrieval"},
			{ID: "cpu-other-host", Kind: "metric_delta"}, {ID: "proc-1", Kind: "process_resource"}, {ID: "proc-2", Kind: "process_resource"},
		},
	}
	retainSupportedAlternatives(state)
	var ids []string
	for _, h := range state.hypotheses {
		ids = append(ids, h.ID)
	}
	require.Equal(t, []string{"lead", "oth", "contradicted", "proc1", "proc2"}, ids)
	require.Equal(t, []string{"cpu-host"}, state.hypotheses[0].EvidenceIDs)
}
