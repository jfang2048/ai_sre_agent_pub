package causalgraph

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAnalyzeRanksChangeAheadOfSymptoms(t *testing.T) {
	result := Analyze(Input{
		Nodes: []Node{
			{ID: "change:deploy", Kind: "change", Label: "trainer rollout", Score: 0.8, Role: "cause"},
			{ID: "service:trainer", Kind: "topology", Label: "trainer-service", Score: 0.4},
			{ID: "symptom:latency", Kind: "signal", Label: "gpu latency spike", Score: 0.6, Role: "symptom"},
		},
		Edges: []Edge{
			{Source: "change:deploy", Target: "service:trainer", Kind: "changes", Weight: 0.8},
			{Source: "service:trainer", Target: "symptom:latency", Kind: "impacts", Weight: 0.9},
		},
		SymptomNodes: []string{"symptom:latency"},
		ImpactScope:  []string{"service:trainer"},
	})

	require.NotEmpty(t, result.Candidates)
	require.Equal(t, "trainer rollout", result.SuspectedRootCauseEntity)
	require.Equal(t, []string{"trainer rollout", "trainer-service", "gpu latency spike"}, result.CausePath)
	require.NotEmpty(t, result.ImpactPath)
}

func TestAnalyzeDoesNotTreatObservationAnchorAsRootCause(t *testing.T) {
	result := Analyze(Input{
		Nodes: []Node{
			{ID: "collector", Kind: "topology", Label: "collector-a", Score: 0.2},
			{ID: "process", Kind: "process", Label: "checkout-api", Score: 0.3},
			{ID: "cpu", Kind: "signal", Label: "CPU usage", Score: 0.5, Role: "symptom"},
		},
		Edges: []Edge{
			{Source: "collector", Target: "process", Kind: "runs", Weight: 0.5},
			{Source: "collector", Target: "cpu", Kind: "emits", Weight: 0.5},
		},
		SymptomNodes: []string{"cpu"},
	})

	require.Equal(t, "checkout-api", result.SuspectedRootCauseEntity)
	require.Empty(t, result.CausePath, "a collector-to-metric link is not a causal explanation")
	for _, candidate := range result.Candidates {
		require.NotEqual(t, "collector-a", candidate.Label)
		require.NotEqual(t, "CPU usage", candidate.Label)
	}
}

func TestAnalyzeKeepsEvidenceBackedTopologyPath(t *testing.T) {
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	result := Analyze(Input{
		Nodes: []Node{
			{ID: "database", Kind: "topology", Label: "database", Score: 0.7, Onset: now},
			{ID: "payment", Kind: "topology", Label: "payment service", Score: 0.3, Onset: now.Add(time.Second)},
			{ID: "timeout", Kind: "signal", Label: "request timeout", Score: 0.5, Role: "symptom"},
		},
		Edges: []Edge{
			{Source: "database", Target: "payment", Kind: "dependency", Weight: 0.8},
			{Source: "payment", Target: "timeout", Kind: "emits", Weight: 0.8},
		},
		SymptomNodes: []string{"timeout"},
	})

	require.Equal(t, []string{"database", "payment service", "request timeout"}, result.CausePath)
}

func TestAnalyzeChoosesStrongerTimedPathAndRejectsShortcuts(t *testing.T) {
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	input := Input{
		Nodes: []Node{
			{ID: "db", Label: "database I/O stalled", Score: .9, Onset: now},
			{ID: "payment", Label: "payment pool exhausted", Score: .6, Onset: now.Add(time.Second)},
			{ID: "gateway", Label: "gateway timed out", Role: "symptom", Onset: now.Add(2 * time.Second)},
			{ID: "collector", Score: .95},
		},
		Edges: []Edge{
			{Source: "db", Target: "collector", Kind: "runs", Weight: 1},
			{Source: "collector", Target: "gateway", Kind: "emits", Weight: 1},
			{Source: "db", Target: "gateway", Kind: "dependency", Weight: .15},
			{Source: "db", Target: "payment", Kind: "dependency", Weight: .9, EvidenceID: "db-payment"},
			{Source: "payment", Target: "gateway", Kind: "dependency", Weight: .9, EvidenceID: "payment-gateway"},
		},
		SymptomNodes: []string{"gateway"},
	}
	want := []string{"database I/O stalled", "payment pool exhausted", "gateway timed out"}
	require.Equal(t, want, Analyze(input).CausePath)
	require.Equal(t, []string{"db-payment", "payment-gateway"}, Analyze(input).CauseEvidenceIDs)

	input.Edges = input.Edges[:2] // Remove the real dependencies, retain the collector shortcut.
	require.Empty(t, Analyze(input).CausePath)
}

func TestAnalyzeDependencyRejectsMissingTiedAndReversedOnsets(t *testing.T) {
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	for name, onset := range map[string]time.Time{"missing": {}, "tied": now, "reversed": now.Add(time.Second)} {
		t.Run(name, func(t *testing.T) {
			require.Empty(t, Analyze(Input{
				Nodes:        []Node{{ID: "upstream", Score: 1, Onset: onset}, {ID: "downstream", Role: "symptom", Onset: now}},
				Edges:        []Edge{{Source: "upstream", Target: "downstream", Kind: "dependency", Weight: 1}},
				SymptomNodes: []string{"downstream"},
			}).CausePath)
		})
	}
}

func TestAnalyzeBoundsPropagationHops(t *testing.T) {
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	input := Input{}
	for i := 0; i <= maxPropagationHops+1; i++ {
		id := strconv.Itoa(i)
		node := Node{ID: id, Kind: "topology", Onset: now.Add(time.Duration(i) * time.Second)}
		if i > 0 {
			node.Role = "symptom" // not a second candidate origin
			input.Edges = append(input.Edges, Edge{Source: strconv.Itoa(i - 1), Target: id, Kind: "dependency", Weight: 1})
		}
		input.Nodes = append(input.Nodes, node)
	}
	input.SymptomNodes = []string{strconv.Itoa(maxPropagationHops)}
	require.Len(t, Analyze(input).CausePath, maxPropagationHops+1)
	input.SymptomNodes = []string{strconv.Itoa(maxPropagationHops + 1)}
	require.Empty(t, Analyze(input).CausePath)
}
