package causalgraph

import (
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

// Node is a typed causal-graph vertex.
type Node struct {
	ID         string            `json:"id"`
	Kind       string            `json:"kind"`
	Label      string            `json:"label"`
	Role       string            `json:"role,omitempty"`
	Score      float64           `json:"score,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
	Onset      time.Time         `json:"onset,omitzero"`
	EvidenceID string            `json:"evidence_id,omitempty"`
}

// Edge is a typed causal relationship or dependency edge.
type Edge struct {
	Source     string  `json:"source"`
	Target     string  `json:"target"`
	Kind       string  `json:"kind"`
	Weight     float64 `json:"weight,omitempty"`
	EvidenceID string  `json:"evidence_id,omitempty"`
}

// Input is the unified graph built from topology, lineage, security, runtime, and change evidence.
type Input struct {
	ClockSkew    time.Duration `json:"-"`
	Nodes        []Node        `json:"nodes"`
	Edges        []Edge        `json:"edges"`
	SymptomNodes []string      `json:"symptom_nodes,omitempty"`
	ImpactScope  []string      `json:"impact_scope,omitempty"`
}

// Candidate is one scored probable-cause candidate.
type Candidate struct {
	NodeID           string   `json:"node_id"`
	Label            string   `json:"label"`
	Kind             string   `json:"kind"`
	Score            float64  `json:"score"`
	Reasons          []string `json:"reasons,omitempty"`
	CausePath        []string `json:"cause_path,omitempty"`
	CauseEvidenceIDs []string `json:"cause_evidence_ids,omitempty"`
	pathStrength     float64
	ImpactPath       []string `json:"impact_path,omitempty"`
	SymptomScore     float64  `json:"symptom_score,omitempty"`
}

// Analysis is the explainable output of causal ranking.
type Analysis struct {
	Candidates               []Candidate `json:"candidates"`
	SuspectedRootCauseEntity string      `json:"suspected_root_cause_entity,omitempty"`
	CausePath                []string    `json:"cause_path,omitempty"`
	CauseEvidenceIDs         []string    `json:"cause_evidence_ids,omitempty"`
	ImpactPath               []string    `json:"impact_path,omitempty"`
}

// Analyze ranks likely causes and derives an explainable cause path and impact path.
func Analyze(in Input) Analysis {
	if len(in.Nodes) == 0 {
		return Analysis{}
	}
	nodeByID := make(map[string]Node, len(in.Nodes))
	outbound := make(map[string][]Edge, len(in.Nodes))
	inbound := make(map[string][]Edge, len(in.Nodes))
	symptoms := make(map[string]struct{}, len(in.SymptomNodes))
	impactTargets := make(map[string]struct{}, len(in.ImpactScope))
	for _, node := range in.Nodes {
		nodeByID[node.ID] = node
	}
	for _, nodeID := range in.SymptomNodes {
		symptoms[nodeID] = struct{}{}
	}
	for _, item := range in.ImpactScope {
		impactTargets[item] = struct{}{}
	}

	// Index only known relationships. Observation edges may locate a terminal
	// symptom, but never count towards a candidate's causal ranking.
	edges := make([]Edge, 0, len(in.Edges))
	for _, edge := range in.Edges {
		source, sourceOK := nodeByID[edge.Source]
		target, targetOK := nodeByID[edge.Target]
		if !sourceOK || !targetOK || edge.Source == edge.Target {
			continue
		}
		edge.Kind = strings.ToLower(strings.TrimSpace(edge.Kind))
		_, symptom := symptoms[edge.Target]
		switch {
		case edge.Kind == "emits" && symptom:
			edges = append(edges, edge)
		case canPropagate(edge.Kind, source.Onset, target.Onset, in.ClockSkew):
			edges = append(edges, edge)
			outbound[edge.Source] = append(outbound[edge.Source], edge)
			inbound[edge.Target] = append(inbound[edge.Target], edge)
		}
	}
	causePaths := strongestPaths(symptoms, edges, nodeByID)
	impactPaths := causePaths
	if len(impactTargets) > 0 {
		impactPaths = strongestPaths(impactTargets, edges, nodeByID)
	} else {
		impactPaths = nil
	}

	candidates := make([]Candidate, 0, len(in.Nodes))
	for _, node := range in.Nodes {
		if _, observed := symptoms[node.ID]; observed {
			continue // an observed symptom is an endpoint, not its own cause
		}
		if strings.EqualFold(node.Role, "symptom") ||
			(strings.EqualFold(node.Kind, "topology") && !strings.EqualFold(node.Role, "cause") && len(outbound[node.ID]) == 0) {
			continue
		}
		score, reasons, symptomScore := rankNode(node, outbound[node.ID], inbound[node.ID], symptoms)
		if score <= 0 {
			continue
		}
		candidate := Candidate{
			NodeID:       node.ID,
			Label:        firstNonEmpty(node.Label, node.ID),
			Kind:         node.Kind,
			Score:        score,
			Reasons:      reasons,
			SymptomScore: symptomScore,
		}
		path := causePaths[node.ID]
		candidate.CausePath = renderPath(path.nodes, nodeByID)
		for _, id := range path.evidence {
			if id != "" && !slices.Contains(candidate.CauseEvidenceIDs, id) {
				candidate.CauseEvidenceIDs = append(candidate.CauseEvidenceIDs, id)
			}
		}
		candidate.pathStrength = path.strength
		candidate.ImpactPath = renderPath(impactPaths[node.ID].nodes, nodeByID)

		candidates = append(candidates, candidate)
	}
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		// Prefer a candidate connected to an actual observed outcome over an
		// isolated high-scoring node, but don't treat path strength as probability.
		if (a.pathStrength > 0) != (b.pathStrength > 0) {
			return a.pathStrength > 0
		}
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		if a.pathStrength != b.pathStrength {
			return a.pathStrength > b.pathStrength
		}
		if a.Label != b.Label {
			return a.Label < b.Label
		}
		return a.NodeID < b.NodeID
	})
	if len(candidates) > 8 {
		candidates = candidates[:8]
	}
	analysis := Analysis{Candidates: candidates}
	if len(candidates) > 0 {
		analysis.SuspectedRootCauseEntity = candidates[0].Label
		analysis.CausePath = append([]string(nil), candidates[0].CausePath...)
		analysis.CauseEvidenceIDs = append([]string(nil), candidates[0].CauseEvidenceIDs...)
		analysis.ImpactPath = append([]string(nil), candidates[0].ImpactPath...)
	}
	return analysis
}

// A dependency edge already points from the provider towards its consumer.
// A dependency admits a propagation hypothesis only when source onsets
// establish a strict order. Containment and connection alone are not causes.
func canPropagate(kind string, before, after time.Time, skew time.Duration) bool {
	switch kind {
	case "dependency":
		return DependencyOrdered(before, after, skew)
	case "changes", "causes", "impacts", "propagates_to":
		return before.IsZero() || after.IsZero() || !after.Before(before)
	default:
		return false
	}
}

// DependencyOrdered compares source-observed anomaly completions. A zero
// budget requires strict ordering; a positive budget allows bounded clock
// disagreement without modifying the source timestamps.
func DependencyOrdered(upstream, downstream time.Time, skew time.Duration) bool {
	if upstream.IsZero() || downstream.IsZero() || skew < 0 || skew > 250*time.Millisecond {
		return false
	}
	return upstream.Before(downstream) || (skew > 0 && !upstream.After(downstream.Add(skew)))
}

func rankNode(node Node, outbound, inbound []Edge, symptoms map[string]struct{}) (float64, []string, float64) {
	score := clamp01(node.Score)
	reasons := make([]string, 0, 6)
	switch strings.ToLower(strings.TrimSpace(node.Kind)) {
	case "change":
		score += 0.35
		reasons = append(reasons, "change event is a possible trigger")
	case "security", "runtime":
		score += 0.22
		reasons = append(reasons, "runtime/security evidence can represent a direct trigger")
	case "process":
		score += 0.12
		reasons = append(reasons, "process lineage can carry the triggering execution path")
	case "topology":
		score += 0.05
	}
	switch strings.ToLower(strings.TrimSpace(node.Role)) {
	case "cause":
		score += 0.10
		reasons = append(reasons, "node was explicitly tagged as a causal candidate")
	case "symptom":
		score -= 0.18
		reasons = append(reasons, "node is more likely a downstream symptom")
	}
	if len(outbound) > 0 {
		score += minFloat(0.16, float64(len(outbound))*0.04)
		reasons = append(reasons, "node has downstream impact edges")
	}
	symptomScore := 0.0
	for _, edge := range outbound {
		if _, ok := symptoms[edge.Target]; ok {
			symptomScore += maxFloat(edge.Weight, 0.20)
		}
	}
	if symptomScore > 0 {
		score += minFloat(0.22, symptomScore*0.22)
		reasons = append(reasons, "node leads to observed symptoms through the graph")
	}
	for _, edge := range inbound {
		if _, ok := symptoms[edge.Source]; ok {
			score -= 0.10
		}
	}
	return clamp01(score), dedupeStrings(reasons), clamp01(symptomScore)
}

const maxPropagationHops = 8

type scoredPath struct {
	nodes    []string
	evidence []string
	strength float64
}

// strongestPaths performs bounded, reverse relaxation from the observed
// outcomes. Paths prefer the product of relation weights, not the fewest hops.
// Keeping only the strongest suffix per node at each depth bounds work by the
// number of edges times the hop limit, rather than enumerating all simple paths.
func strongestPaths(targets map[string]struct{}, edges []Edge, nodes map[string]Node) map[string]scoredPath {
	if len(targets) == 0 {
		return nil
	}
	suffixes := make(map[string]scoredPath, len(targets))
	for target := range targets {
		if node, ok := nodes[target]; ok {
			suffixes[target] = scoredPath{[]string{target}, []string{node.EvidenceID}, 1}
		}
	}
	best := make(map[string]scoredPath)
	for depth := 0; depth < maxPropagationHops && len(suffixes) > 0; depth++ {
		next := make(map[string]scoredPath, len(suffixes))
		for _, edge := range edges {
			suffix, ok := suffixes[edge.Target]
			_, fromTarget := targets[edge.Source]
			if !ok || fromTarget || slices.Contains(suffix.nodes, edge.Source) ||
				(edge.Kind == "emits" && len(suffix.nodes) != 1) {
				continue
			}
			weight := edge.Weight
			if math.IsNaN(weight) || math.IsInf(weight, 0) || weight < 0 {
				continue
			}
			if weight == 0 {
				weight = 0.5
			}
			path := scoredPath{
				nodes:    append([]string{edge.Source}, suffix.nodes...),
				evidence: append([]string{nodes[edge.Source].EvidenceID, edge.EvidenceID}, suffix.evidence...),
				strength: suffix.strength * clamp01(weight) * 0.95,
			}
			if strongerPath(path, next[edge.Source]) {
				next[edge.Source] = path
			}
			// A terminal observation can complete a chain, never start one.
			if edge.Kind != "emits" && strongerPath(path, best[edge.Source]) {
				best[edge.Source] = path
			}
		}
		suffixes = next
	}
	return best
}

func strongerPath(a, b scoredPath) bool {
	if a.strength != b.strength {
		return a.strength > b.strength
	}
	if cmp := slices.Compare(a.nodes, b.nodes); cmp != 0 {
		return cmp < 0
	}
	return slices.Compare(a.evidence, b.evidence) < 0
}

func renderPath(path []string, nodeByID map[string]Node) []string {
	if len(path) == 0 {
		return nil
	}
	out := make([]string, 0, len(path))
	for _, nodeID := range path {
		if node, ok := nodeByID[nodeID]; ok {
			out = append(out, firstNonEmpty(node.Label, node.ID))
			continue
		}
		out = append(out, nodeID)
	}
	return out
}

func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, item := range in {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		key := strings.ToLower(item)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, item)
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func clamp01(v float64) float64 {
	switch {
	case v < 0:
		return 0
	case v > 1:
		return 1
	default:
		return v
	}
}

func minFloat(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}
