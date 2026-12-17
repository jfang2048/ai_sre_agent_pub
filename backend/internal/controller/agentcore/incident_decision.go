package agent

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jfang2048/ai_sre_agent_pub/internal/controller/ingest"
)

func SynthesizeIncident(state *workflowState) IncidentSynthesis {
	if state == nil {
		return IncidentSynthesis{}
	}
	signals := make([]IncidentGroupedSignal, 0, 16)
	for _, signal := range topTriggeredSignals(state.riskSignals, 8) {
		signals = append(signals, IncidentGroupedSignal{
			SignalID:     signal.ID,
			SignalType:   signal.Name,
			Source:       "metrics",
			Scope:        signal.Scope,
			Entity:       signal.Entity,
			Severity:     signal.Severity,
			Score:        signal.Score,
			Summary:      fmt.Sprintf("%s deviated %.1f%% from baseline on %s", signal.Name, signal.DeltaPercent, signal.Entity),
			EvidenceIDs:  []string{fmt.Sprintf("ev-%s", sanitizeID(signal.ID))},
			LastObserved: signal.LastObservedAt,
		})
	}
	for _, event := range state.investigationEvents {
		signals = append(signals, IncidentGroupedSignal{
			SignalID:     event.ID,
			SignalType:   event.Title,
			Source:       "eventization",
			Scope:        firstNonEmpty(event.Scope, "node"),
			Entity:       firstNonEmpty(event.Entity, state.collectorID, "fleet"),
			Severity:     firstNonEmpty(event.Severity, "medium"),
			Score:        clamp01(event.Confidence),
			Summary:      firstNonEmpty(event.Summary, event.Symptom),
			EvidenceIDs:  []string{event.ID},
			LastObserved: state.now,
		})
		if len(signals) >= 10 {
			break
		}
	}
	for _, finding := range state.security.StructuredFindings {
		signals = append(signals, IncidentGroupedSignal{
			SignalID:     firstNonEmpty(finding.FindingID, finding.EvidenceID, sanitizeID(finding.Category+"-"+finding.Summary)),
			SignalType:   firstNonEmpty(finding.Category, "security"),
			Source:       firstNonEmpty(finding.Source, "security_audit"),
			Scope:        firstNonEmpty(finding.Scope, "node"),
			Entity:       firstNonEmpty(state.collectorID, "fleet"),
			Severity:     firstNonEmpty(finding.Severity, "medium"),
			Score:        clamp01(finding.Confidence),
			Summary:      firstNonEmpty(finding.Summary, finding.Description),
			EvidenceIDs:  dedupeStrings([]string{finding.EvidenceID, finding.FindingID}),
			LastObserved: state.now,
		})
		if len(signals) >= 12 {
			break
		}
	}
	for _, event := range state.ebpf.RuntimeEvents {
		signals = append(signals, IncidentGroupedSignal{
			SignalID:     firstNonEmpty(event.EvidenceID, sanitizeID(event.Category+"-"+event.Type+"-"+event.PID)),
			SignalType:   firstNonEmpty(event.Type, event.Category, "runtime_event"),
			Source:       "trace_query",
			Scope:        firstNonEmpty(event.NodeScope, "node"),
			Entity:       firstNonEmpty(event.PID, state.collectorID, "fleet"),
			Severity:     firstNonEmpty(event.Severity, "medium"),
			Score:        clamp01(event.Confidence),
			Summary:      firstNonEmpty(event.Description, fmt.Sprintf("%s %s", event.Category, event.Type)),
			EvidenceIDs:  dedupeStrings([]string{event.EvidenceID}),
			LastObserved: event.Timestamp,
		})
		if len(signals) >= 16 {
			break
		}
	}

	impactedScope := make([]string, 0, 12)
	for _, row := range state.scopeRisks {
		if strings.TrimSpace(row.Entity) == "" {
			continue
		}
		impactedScope = append(impactedScope, fmt.Sprintf("%s/%s", row.Scope, row.Entity))
	}
	for _, signal := range signals {
		if strings.TrimSpace(signal.Entity) == "" {
			continue
		}
		impactedScope = append(impactedScope, fmt.Sprintf("%s/%s", signal.Scope, signal.Entity))
	}
	impactedScope = dedupeStrings(impactedScope)
	if len(impactedScope) > 10 {
		impactedScope = impactedScope[:10]
	}

	correlationReasons := make([]string, 0, 8)
	for _, co := range state.cooccurrences {
		correlationReasons = append(correlationReasons, truncateString(co.Explanation, 180))
		if len(correlationReasons) >= 5 {
			break
		}
	}
	if len(state.logsData.RecentDeploys) > 0 {
		correlationReasons = append(correlationReasons, "recent rollout overlaps with the incident window")
	}
	if len(state.security.StructuredFindings) > 0 && len(state.ebpf.RuntimeEvents) > 0 {
		correlationReasons = append(correlationReasons, "runtime behavior and security findings overlap in the same window")
	}
	correlationReasons = dedupeStrings(correlationReasons)

	topOffenders := make([]string, 0, 8)
	if state.metricsData.Node != nil {
		for _, item := range topProcessResources(state.metricsData.Node, 4) {
			topOffenders = append(topOffenders, processDisplayName(item))
		}
	}
	for _, edge := range state.lineage.Paths {
		if len(topOffenders) >= 8 {
			break
		}
		topOffenders = append(topOffenders, truncateString(edge, 140))
	}
	topOffenders = dedupeStrings(topOffenders)

	timelineTransitions := summarizeTimelineTransitions(state)
	neighborhood := summarizeTopologyNeighborhood(state)
	severity := incidentSeverity(signals, state.risk.RiskLevel)
	confidence := incidentConfidence(state, signals)
	candidate := detectIncidentRootCauseCluster(state, signals)
	summary := incidentSummary(state, signals, severity, candidate)
	incidentID := fmt.Sprintf("inc-%s", sanitizeID(state.workflowID))
	if strings.TrimSpace(state.rca.IncidentID) != "" {
		incidentID = state.rca.IncidentID
	}

	return IncidentSynthesis{
		IncidentID:                incidentID,
		Summary:                   summary,
		GroupedSignals:            signals,
		ImpactedScope:             impactedScope,
		TimeWindow:                TimeWindow{Start: state.now.Add(-state.window), End: state.now},
		Severity:                  severity,
		Confidence:                confidence,
		CandidateRootCauseCluster: candidate,
		CorrelationReasons:        correlationReasons,
		TopOffenders:              topOffenders,
		TimelineTransitions:       timelineTransitions,
		TopologyNeighborhood:      neighborhood,
	}
}

func summarizeTimelineTransitions(state *workflowState) []string {
	if state == nil {
		return nil
	}
	out := make([]string, 0, 6)
	for _, bucket := range state.logsData.Timeline {
		if bucket.Total == 0 {
			continue
		}
		out = append(out, fmt.Sprintf("logs=%d around %s", bucket.Total, bucket.Start.UTC().Format(time.RFC3339)))
		if len(out) >= 3 {
			break
		}
	}
	for _, stage := range state.stages {
		if strings.TrimSpace(stage.Name) == "" {
			continue
		}
		out = append(out, fmt.Sprintf("%s=%s", stage.Name, stage.Status))
		if len(out) >= 6 {
			break
		}
	}
	return dedupeStrings(out)
}

func summarizeTopologyNeighborhood(state *workflowState) []string {
	if state == nil {
		return nil
	}
	out := make([]string, 0, 8)
	for _, node := range state.topoData.Snapshot.Nodes {
		out = append(out, fmt.Sprintf("%s/%s", node.Type, firstNonEmpty(node.Name, node.ID)))
		if len(out) >= 5 {
			break
		}
	}
	for _, edge := range state.topoData.Snapshot.Edges {
		out = append(out, fmt.Sprintf("%s -> %s (%s)", edge.Source, edge.Target, edge.Kind))
		if len(out) >= 8 {
			break
		}
	}
	return dedupeStrings(out)
}

func incidentSeverity(signals []IncidentGroupedSignal, riskLevel string) string {
	if strings.EqualFold(strings.TrimSpace(riskLevel), "critical") {
		return "critical"
	}
	maxRank := severityRank(strings.TrimSpace(riskLevel))
	for _, signal := range signals {
		if rank := severityRank(signal.Severity); rank > maxRank {
			maxRank = rank
		}
	}
	return severityFromRank(maxRank)
}

func incidentConfidence(state *workflowState, signals []IncidentGroupedSignal) float64 {
	if state == nil {
		return 0
	}
	confidence := clamp01(state.risk.RiskScore * 0.7)
	if len(signals) >= 3 {
		confidence = clamp01(confidence + 0.12)
	}
	if len(state.cooccurrences) > 0 {
		confidence = clamp01(confidence + 0.08)
	}
	if len(state.security.StructuredFindings) > 0 && len(state.ebpf.RuntimeEvents) > 0 {
		confidence = clamp01(confidence + 0.08)
	}
	if len(state.retrievedDocs) > 0 {
		confidence = clamp01(confidence + 0.05)
	}
	return applyTelemetryConfidenceLimit(confidence, state.telemetryQuality)
}

func detectIncidentRootCauseCluster(state *workflowState, signals []IncidentGroupedSignal) string {
	if state == nil {
		return "insufficient evidence"
	}
	if len(state.hypotheses) > 0 && strings.TrimSpace(state.hypotheses[0].Title) != "" {
		return state.hypotheses[0].Title
	}
	type scoreRow struct {
		category string
		score    float64
	}
	buckets := map[string]float64{}
	for _, signal := range signals {
		low := strings.ToLower(strings.TrimSpace(signal.SignalType + " " + signal.Summary))
		switch {
		case strings.Contains(low, "gpu"), strings.Contains(low, "cuda"), strings.Contains(low, "pcie"):
			buckets["gpu contention or device pressure"] += signal.Score
		case strings.Contains(low, "security"), strings.Contains(low, "permission"), strings.Contains(low, "listener"), strings.Contains(low, "outbound"):
			buckets["security exposure or policy drift"] += signal.Score
		case strings.Contains(low, "network"), strings.Contains(low, "retransmit"), strings.Contains(low, "connect"), strings.Contains(low, "socket"):
			buckets["network congestion or connection churn"] += signal.Score
		case strings.Contains(low, "io"), strings.Contains(low, "disk"), strings.Contains(low, "storage"):
			buckets["storage or IO bottleneck"] += signal.Score
		case strings.Contains(low, "memory"), strings.Contains(low, "oom"), strings.Contains(low, "rss"):
			buckets["memory pressure and reclaim"] += signal.Score
		default:
			buckets["cpu scheduling contention or multi-resource saturation"] += signal.Score
		}
	}
	rows := make([]scoreRow, 0, len(buckets))
	for category, score := range buckets {
		rows = append(rows, scoreRow{category: category, score: score})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].score > rows[j].score })
	if len(rows) == 0 {
		return "insufficient evidence"
	}
	total := 0.0
	significant := 0
	for _, row := range rows {
		total += row.score
	}
	threshold := maxFloat(0.18, total*0.15)
	for _, row := range rows {
		if row.score >= threshold {
			significant++
		}
	}
	if significant >= 3 && total > 0 && rows[0].score < total*0.55 {
		return "distributed resource contention"
	}
	return rows[0].category
}

func incidentSummary(state *workflowState, signals []IncidentGroupedSignal, severity, cluster string) string {
	if state == nil {
		return "incident synthesis unavailable"
	}
	parts := []string{strings.ToUpper(firstNonEmpty(severity, "medium"))}
	if len(signals) > 0 {
		names := make([]string, 0, minInt(3, len(signals)))
		for _, signal := range signals {
			names = append(names, firstNonEmpty(signal.SignalType, signal.SignalID))
			if len(names) >= 3 {
				break
			}
		}
		parts = append(parts, fmt.Sprintf("incident grouped from %s", strings.Join(dedupeStrings(names), ", ")))
	}
	if strings.TrimSpace(cluster) != "" {
		parts = append(parts, fmt.Sprintf("candidate cluster: %s", cluster))
	}
	if len(state.cooccurrences) > 0 {
		parts = append(parts, "multi-signal co-occurrence confirmed")
	}
	return strings.Join(parts, "; ")
}

func EvaluateActionPolicy(rec WorkflowRecommendation, incidentConfidence float64) ActionPolicyDecision {
	policy := ActionPolicyDecision{
		Status:           "allowed",
		Reason:           "read-only or low-impact action",
		ExecutionLevel:   recommendationExecutionLevel(rec),
		RequiresApproval: rec.RequiresApproval,
		DryRunRequired:   rec.DryRunDefault || !rec.Safe,
		RollbackRequired: !rec.Safe,
	}
	missing := make([]string, 0, 2)
	if !rec.Safe && strings.TrimSpace(firstNonEmpty(rec.RollbackHint, rec.RollbackConsideration)) == "" {
		missing = append(missing, "rollback_plan")
	}
	if rec.Confidence > 0 && rec.Confidence < 0.40 {
		missing = append(missing, "confidence")
	}
	if incidentConfidence > 0 && incidentConfidence < 0.40 && !rec.Safe {
		missing = append(missing, "workflow_confidence")
	}
	if len(missing) > 0 {
		policy.MissingConditions = dedupeStrings(missing)
		policy.ExecutionLevel = "suggest_only"
		if containsString(policy.MissingConditions, "rollback_plan") {
			policy.Status = "missing_rollback"
			policy.Reason = "impactful action is missing a rollback plan"
		} else {
			policy.Status = "insufficient_confidence"
			policy.Reason = "impactful action is not justified by enough evidence"
		}
		return policy
	}
	if rec.RequiresApproval || !rec.Safe {
		policy.Status = "allowed_with_approval"
		policy.Reason = firstNonEmpty(rec.ApprovalReason, "impactful action requires human approval")
		policy.ExecutionLevel = "approval_required"
		return policy
	}
	return policy
}

func recommendationExecutionLevel(rec WorkflowRecommendation) string {
	switch {
	case rec.RequiresApproval || !rec.Safe:
		return "approval_required"
	case rec.DryRunDefault:
		return "dry_run"
	default:
		return "auto_execute"
	}
}

func severityRank(severity string) int {
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case "critical":
		return 4
	case "high":
		return 3
	case "medium", "warning":
		return 2
	default:
		return 1
	}
}

func severityFromRank(rank int) string {
	switch {
	case rank >= 4:
		return "critical"
	case rank == 3:
		return "high"
	case rank == 2:
		return "medium"
	default:
		return "low"
	}
}

func containsString(values []string, target string) bool {
	target = strings.TrimSpace(target)
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), target) {
			return true
		}
	}
	return false
}

func recommendationFromFields(
	id, category, priority, summary, details, scope string,
	checks []string,
	safe, dryRunDefault, requiresApproval, reversible bool,
	rollbackHint, approvalReason, rationale, expectedImpact, riskLevel string,
	confidence float64,
	evidenceIDs []string,
) WorkflowRecommendation {
	rec := WorkflowRecommendation{
		ID:                    id,
		Category:              category,
		Priority:              priority,
		Summary:               summary,
		Details:               details,
		Scope:                 scope,
		Checks:                dedupeStrings(checks),
		Safe:                  safe,
		DryRunDefault:         dryRunDefault,
		RequiresApproval:      requiresApproval,
		ApprovalReason:        approvalReason,
		Reversible:            reversible,
		RollbackHint:          rollbackHint,
		Rationale:             rationale,
		ExpectedImpact:        expectedImpact,
		RiskLevel:             firstNonEmpty(riskLevel, priority),
		Confidence:            clamp01(confidence),
		EvidenceIDs:           dedupeStrings(evidenceIDs),
		RollbackConsideration: rollbackHint,
	}
	rec.ExecutionLevel = recommendationExecutionLevel(rec)
	rec.Preconditions = recommendationPreconditions(rec)
	rec.BlastRadius = recommendationBlastRadius(rec)
	rec.IdempotencyNote = recommendationIdempotency(rec)
	rec.Timeout = recommendationTimeout(rec)
	rec.OperatorJustification = recommendationJustification(rec)
	return rec
}

func recommendationPreconditions(rec WorkflowRecommendation) []string {
	conditions := make([]string, 0, 4)
	if rec.Scope != "" {
		conditions = append(conditions, "confirm incident scope still matches "+rec.Scope)
	}
	if rec.DryRunDefault {
		conditions = append(conditions, "run dry-run first and review outcome")
	}
	if rec.RequiresApproval {
		conditions = append(conditions, "capture explicit operator approval before execution")
	}
	if !rec.Safe {
		conditions = append(conditions, "verify rollback plan and current blast radius before execution")
	}
	return dedupeStrings(conditions)
}

func recommendationBlastRadius(rec WorkflowRecommendation) string {
	if strings.TrimSpace(rec.Scope) != "" {
		return "scoped to " + strings.TrimSpace(rec.Scope)
	}
	if rec.Safe {
		return "read-only diagnostic scope"
	}
	return "production service scope may change"
}

func recommendationIdempotency(rec WorkflowRecommendation) string {
	if rec.Safe {
		return "read-only repeatable check"
	}
	if rec.Reversible {
		return "repeat only after validating the previous action outcome and rollback state"
	}
	return "not guaranteed idempotent; repeat only with manual operator review"
}

func recommendationTimeout(rec WorkflowRecommendation) string {
	if rec.Safe {
		return "30s"
	}
	return "2m"
}

func recommendationJustification(rec WorkflowRecommendation) string {
	if strings.TrimSpace(rec.Rationale) != "" {
		return strings.TrimSpace(rec.Rationale)
	}
	if rec.Safe {
		return "low-risk diagnostic step to gather missing evidence"
	}
	return "impactful action is only justified after scoped evidence review"
}

func ensureInitialHypotheses(state *workflowState) {
	if state == nil || len(state.hypotheses) > 0 {
		return
	}
	hypotheses := generateDeterministicHypotheses(state)
	for _, hypothesis := range hypotheses {
		state.hypotheses = append(state.hypotheses, hypothesis)
		state.hypothesisUpdates = append(state.hypothesisUpdates, HypothesisUpdate{
			Timestamp:     time.Now().UTC(),
			HypothesisID:  hypothesis.ID,
			Action:        "created",
			OldConfidence: 0,
			NewConfidence: hypothesis.Confidence,
			Reason:        "seeded from grouped incident evidence",
		})
	}
	rerankHypotheses(state)
}

func generateDeterministicHypotheses(state *workflowState) []RCAHypothesis {
	if state == nil {
		return nil
	}
	hypotheses := make([]RCAHypothesis, 0, 8)
	appendHypothesis := func(id, title string, confidence float64, description string) {
		id = strings.TrimSpace(id)
		if id == "" || title == "" {
			return
		}
		hypotheses = append(hypotheses, RCAHypothesis{
			ID:          id,
			Title:       title,
			Confidence:  clamp01(confidence),
			Description: description,
		})
	}
	for _, event := range state.investigationEvents {
		if strings.TrimSpace(event.ProbableCause) == "" {
			continue
		}
		appendHypothesis(
			fmt.Sprintf("h-%s", sanitizeID(event.ID)),
			event.ProbableCause,
			clamp01(maxFloat(event.Confidence, 0.42)),
			firstNonEmpty(event.Summary, event.Symptom),
		)
	}
	for _, signal := range topTriggeredSignals(state.riskSignals, state.engine.cfg.MaxHypotheses) {
		title := hypothesisTitleFromSignal(signal.Name)
		confidence := clamp01(signal.Score * (1.0 / maxFloat(signal.Weight, 0.01)))
		appendHypothesis(
			fmt.Sprintf("h-%s", sanitizeID(signal.ID)),
			title,
			confidence,
			fmt.Sprintf("%s inferred from %s trend acceleration %.3f and baseline delta %.1f%%", title, signal.Name, signal.Acceleration, signal.DeltaPercent),
		)
	}
	for _, hypothesis := range processAttributedHypotheses(state) {
		hypotheses = append(hypotheses, hypothesis)
	}
	cluster := strings.ToLower(strings.TrimSpace(state.incident.CandidateRootCauseCluster))
	switch {
	case strings.Contains(cluster, "gpu"):
		appendHypothesis("h-gpu", state.incident.CandidateRootCauseCluster, clamp01(state.incident.Confidence), "incident synthesis grouped GPU pressure, process attribution, and throughput anomalies")
	case strings.Contains(cluster, "distributed resource contention"), strings.Contains(cluster, "multi-resource"):
		appendHypothesis("h-distributed-resource", "distributed resource contention", clamp01(maxFloat(state.incident.Confidence, 0.58)), "incident synthesis found balanced pressure across CPU, network, and storage domains in the same window")
	}
	if len(state.logsData.RecentDeploys) > 0 {
		appendHypothesis("h-recent-deploy", "recent deployment/regression", 0.62, "recent rollout/deployment signals co-occur with incident window")
	}
	for _, link := range state.changeLinks {
		title := firstNonEmpty(link.HypothesisHint, hypothesisTitleForChangeCategory(link.Category), link.Summary)
		appendHypothesis(
			fmt.Sprintf("h-change-%s", sanitizeID(firstNonEmpty(link.ChangeID, title))),
			title,
			clamp01(maxFloat(link.CorrelationScore, 0.54)),
			firstNonEmpty(link.ImpactSummary, link.Summary),
		)
	}
	for _, insight := range state.adaptiveBaselines {
		if insight.Classification == "" || insight.Classification == "stable" {
			continue
		}
		appendHypothesis(
			fmt.Sprintf("h-baseline-%s", sanitizeID(insight.Dimension)),
			hypothesisTitleForAdaptiveBaseline(insight),
			clamp01(0.42+absFloat(insight.DeltaPercent)/200.0),
			insight.Explanation,
		)
	}
	if len(state.security.Findings) > 0 {
		appendHypothesis("h-security", "security or permission misconfiguration", clamp01(0.45+state.security.Score*0.4), "security findings align with the incident window and impacted scope")
	}
	return dedupeHypotheses(hypotheses)
}

// processAttributedHypotheses promotes a root-cause candidate only when host
// pressure is corroborated by a specific process and, for storage, a matching
// observation from the scoped log index.
func processAttributedHypotheses(state *workflowState) []RCAHypothesis {
	if state == nil || state.metricsData.Node == nil {
		return nil
	}
	var out []RCAHypothesis
	for _, process := range attributionProcesses(state.metricsData.Node) {
		if process == nil {
			continue
		}
		name := processDisplayName(process)
		if name == "" {
			continue
		}
		if cpuPressure := strongestTriggeredSignal(state.riskSignals, "cpu"); cpuPressure != nil &&
			(cpuPressure.Severity == "high" || cpuPressure.Severity == "critical") {
			cpuPercent := processSignalMax(process, "rca_cpu_process_percent", "node_process_cpu_percent")
			if cpuPercent >= 70 {
				confidence := 0.84
				if logsCorroborateProcess(state.logsData.Snippets, name, "cpu", "run queue", "scheduler") {
					confidence = 0.93
				}
				out = append(out, RCAHypothesis{
					ID:            "h-process-cpu-" + sanitizeID(name),
					Title:         "cpu scheduling contention in " + name,
					ProcessEntity: name,
					Confidence:    confidence,
					Description:   fmt.Sprintf("CPU pressure is high and process %s is using %.1f%% CPU; process-level attribution distinguishes this workload from correlated host symptoms.", name, cpuPercent),
				})
			}
		}

		if !hasHighStoragePressure(state.riskSignals) {
			continue
		}
		if process.StorageIOBytesPerSecond > 0 && processStorageLog(state, process) != nil {
			out = append(out, RCAHypothesis{
				ID:            "h-process-storage-" + sanitizeID(name),
				Title:         "storage I/O contention in " + name,
				ProcessEntity: name,
				Confidence:    0.88,
				Description:   "Host storage pressure coincides with measured process I/O and a scoped log reporting storage contention; this corroborates involvement, not the initiating cause.",
			})
		}
	}
	return out
}

func processAttributionEvidence(state *workflowState) []RCAEvidence {
	if state == nil || state.metricsData.Node == nil {
		return nil
	}
	var evidence []RCAEvidence
	for _, process := range attributionProcesses(state.metricsData.Node) {
		if process == nil {
			continue
		}
		name := processDisplayName(process)
		if name == "" {
			continue
		}
		if cpuPercent := processSignalMax(process, "rca_cpu_process_percent", "node_process_cpu_percent"); cpuPercent >= 70 {
			evidence = append(evidence, RCAEvidence{
				ID: fmt.Sprintf("ev-process-cpu-%s", sanitizeID(name)), Kind: "process_resource", Source: "metrics_query",
				Scope: "process", Entity: name, Summary: fmt.Sprintf("process %s CPU usage %.1f%%", name, cpuPercent),
				MetricName: "node_process_cpu_percent", Value: cpuPercent, Timestamp: process.LastSeen,
			})
		}
		if log, ioRate := processStorageLog(state, process), process.StorageIOBytesPerSecond; ioRate > 0 && log != nil {
			evidence = append(evidence, RCAEvidence{
				ID: "ev-process-storage-" + sanitizeID(name), Kind: "process_resource", Source: "metrics_query",
				Scope: "process", Entity: name, Summary: fmt.Sprintf("process %s observed with %.1f bytes per second of I/O", name, ioRate),
				MetricName: "node_process_io_bytes_per_second", Value: ioRate, Timestamp: process.StorageIOObservedAt,
			})
			evidence = append(evidence, RCAEvidence{
				ID: "ev-process-storage-log-" + sanitizeID(name), Kind: "process_storage_log", Source: "logs_query",
				Scope: "process", Entity: name, Summary: "scoped log reports storage contention", Timestamp: log.timestamp,
				SourceReference: fmt.Sprintf("logindex:%d", log.id),
			})
		}
	}
	return evidence
}

// Process name by itself is not a join key for multiple instances on the
// collector. Do not select one of several namesakes or sanitized-ID collisions.
func attributionProcesses(node *ingest.NodeSnapshot) []*ingest.ProcessResourceSample {
	counts := make(map[string]int)
	for _, process := range node.ProcessResources {
		if process != nil {
			counts[sanitizeID(processDisplayName(process))]++
		}
	}
	rows := topProcessResources(node, 10)
	return slices.DeleteFunc(rows, func(process *ingest.ProcessResourceSample) bool {
		name := sanitizeID(processDisplayName(process))
		return name == "" || counts[name] != 1
	})
}

func processStorageLog(state *workflowState, process *ingest.ProcessResourceSample) *storageLogObservation {
	if state.collectorID == "" || process.Name == "" || process.StorageIOObservedAt.IsZero() || process.StorageIOObservedAt.After(state.now) || state.window <= 0 {
		return nil
	}
	start := state.now.Add(-min(state.window, 5*time.Minute))
	if process.StorageIOObservedAt.Before(start) {
		return nil
	}
	for i := range state.logsData.StorageObservations {
		entry := &state.logsData.StorageObservations[i]
		if entry.collector != state.collectorID || entry.process != process.Name || entry.timestamp.Before(start) ||
			entry.timestamp.After(state.now) || (entry.pid != "" && entry.pid != process.PID) {
			continue
		}
		return entry
	}
	return nil
}

func processSignalMax(process *ingest.ProcessResourceSample, names ...string) float64 {
	if process == nil {
		return 0
	}
	var value float64
	for _, name := range names {
		value = maxFloat(value, process.SignalValues[name])
	}
	return value
}

func strongestTriggeredSignal(signals []JointRiskSignal, needle string) *JointRiskSignal {
	var strongest *JointRiskSignal
	for i := range signals {
		signal := &signals[i]
		if !signal.Triggered || !strings.Contains(strings.ToLower(signal.ID+" "+signal.Name), needle) {
			continue
		}
		if strongest == nil || signal.Score > strongest.Score {
			strongest = signal
		}
	}
	return strongest
}

func hasHighStoragePressure(signals []JointRiskSignal) bool {
	for _, signal := range signals {
		if signal.Triggered && (signal.Severity == "high" || signal.Severity == "critical") &&
			hasStorageEvidenceTerm(strings.ToLower(signal.ID+" "+signal.Name)) {
			return true
		}
	}
	return false
}

// A scoped log can identify who reported the wait even when no process I/O
// sample can be joined to it. Do not infer a saturated pool, a process cause,
// or a propagation path. The observation does not increase confidence.
func linkStorageReporter(state *workflowState) {
	if state.collectorID == "" || state.window <= 0 || !hasHighStoragePressure(state.riskSignals) {
		return
	}
	start := state.now.Add(-min(state.window, 5*time.Minute))
	var report *storageLogObservation
	for i := range state.logsData.StorageObservations {
		entry := &state.logsData.StorageObservations[i]
		if entry.collector != state.collectorID || entry.timestamp.Before(start) || entry.timestamp.After(state.now) ||
			entry.process == "" || entry.process != sanitizeID(entry.process) {
			continue
		}
		if report != nil && report.process != entry.process {
			return // multiple reporters: keep the node-level description
		}
		if report == nil || entry.timestamp.After(report.timestamp) {
			report = entry
		}
	}
	if report == nil {
		return
	}
	for i := range state.hypotheses {
		h := &state.hypotheses[i]
		if h.Title != "storage io bottleneck" || len(h.ContradictingEvidenceIDs) > 0 {
			continue
		}
		// Require independent host measurements in this hypothesis. A log
		// alone cannot establish storage pressure or identify its source.
		supported := slices.ContainsFunc(state.evidence, func(item RCAEvidence) bool {
			return item.Kind == "metric_delta" && item.Scope == "node" && item.Entity == state.collectorID &&
				slices.Contains(h.EvidenceIDs, item.ID) && hasStorageEvidenceTerm(strings.ToLower(item.MetricName)) &&
				!item.Timestamp.Before(start) && !item.Timestamp.After(state.now)
		})
		if !supported {
			continue
		}
		reporter := report.process
		if databaseProcessName(reporter) {
			reporter = "database " + reporter
		}
		h.Title += " reported by " + reporter
		const id = "ev-storage-reporter"
		h.EvidenceIDs = append([]string{id}, h.EvidenceIDs...)
		state.evidence = append(state.evidence, RCAEvidence{
			ID: id, Kind: "storage_reporter_log", Source: "logs_query",
			Scope: "process", Entity: report.process, Timestamp: report.timestamp,
			Summary:         "Scoped log reports storage contention; reporter is not necessarily the cause.",
			SourceReference: fmt.Sprintf("logindex:%d", report.id),
		})
		return
	}
}

func databaseProcessName(name string) bool {
	value := strings.ToLower(strings.TrimSpace(name))
	tokens := strings.FieldsFunc(value, func(r rune) bool { return !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') })
	products := map[string]struct{}{
		"postgres": {}, "postgresql": {}, "postmaster": {}, "mysql": {}, "mysqld": {},
		"mariadb": {}, "mariadbd": {}, "mongod": {}, "mongodb": {}, "cockroach": {}, "cockroachdb": {}, "database": {},
	}
	for _, token := range tokens {
		if token == "exporter" {
			return false
		}
	}
	for _, token := range tokens {
		if _, ok := products[token]; ok {
			return true
		}
	}
	return false
}

func logsCorroborateProcess(snippets []string, process string, needles ...string) bool {
	process = strings.ToLower(strings.TrimSpace(process))
	for _, snippet := range snippets {
		text := strings.ToLower(snippet)
		if process != "" && !strings.Contains(text, process) {
			continue
		}
		for _, needle := range needles {
			if strings.Contains(text, needle) {
				return true
			}
		}
	}
	return false
}

func updateHypothesesFromToolResult(state *workflowState, step AgentPlanStep, result workflowToolResult) {
	if state == nil {
		return
	}
	ensureInitialHypotheses(state)
	switch step.Tool {
	case ToolMetrics:
		for i := range state.hypotheses {
			bump := 0.0
			title := strings.ToLower(state.hypotheses[i].Title)
			switch {
			case strings.Contains(title, "cpu") && hasTriggeredRiskSignalLike(state, "cpu"):
				bump = 0.08
			case strings.Contains(title, "memory") && hasTriggeredRiskSignalLike(state, "memory"):
				bump = 0.08
			case hasStorageEvidenceTerm(title):
				if hasTriggeredRiskSignalLike(state, "io", "disk") {
					bump = 0.08
				}
			case strings.Contains(title, "network") && hasTriggeredRiskSignalLike(state, "network", "retrans", "softnet"):
				bump = 0.08
			case strings.Contains(title, "gpu") && hasTriggeredRiskSignalLike(state, "gpu"):
				bump = 0.10
			}
			if bump > 0 {
				recordHypothesisConfidence(state, i, bump, "supported by metrics evidence")
			}
		}
	case ToolLogs:
		data, _ := result.Data.(logsToolData)
		if len(data.RecentDeploys) > 0 {
			upsertHypothesis(state, "h-recent-deploy", "recent deployment/regression", 0.08, "log bursts overlap with a recent rollout")
		}
		if data.Errors+data.Warnings == 0 && expectsLogBurst(state) {
			decayHypothesisByKeyword(state, "deploy", 0.06, "log burst hypothesis weakened by missing logs")
		}
	case ToolSecurity:
		data, _ := result.Data.(securityToolData)
		if len(data.StructuredFindings) > 0 {
			upsertHypothesis(state, "h-security", "security or permission misconfiguration", 0.10, "collector-side security findings support a policy or exposure issue")
		} else {
			decayHypothesisByKeyword(state, "security", 0.08, "security findings did not confirm the suspicion")
		}
	case ToolChangeQuery:
		data, _ := result.Data.(changeToolData)
		for _, event := range data.Events {
			upsertHypothesis(state,
				fmt.Sprintf("h-change-%s", sanitizeID(firstNonEmpty(event.Event.ChangeID, event.Event.Category))),
				firstNonEmpty(strings.Join(event.HypothesisHints, " / "), hypothesisTitleForChangeCategory(event.Event.Category), event.Event.Summary),
				maxFloat(0.06, event.ChangeScore*0.12),
				firstNonEmpty(event.ImpactSummary, event.Event.Summary),
			)
		}
	case ToolEBPFQuery:
		data, _ := result.Data.(ebpfToolData)
		if len(data.RuntimeEvents) > 0 {
			if data.NetworkBehaviorSummary.UnexpectedOutbound > 0 || data.NetworkBehaviorSummary.AbnormalBindPorts > 0 {
				upsertHypothesis(state, "h-runtime-network", "network congestion or connection churn", 0.08, "kernel runtime events show connection churn or abnormal bind behavior")
			}
			if len(data.ProcessGraph.Edges) > 0 {
				upsertHypothesis(state, "h-runtime-process", "runtime process behavior anomaly", 0.06, "kernel runtime events and process lineage show abnormal execution behavior")
			}
		}
	case ToolGPU:
		data, _ := result.Data.(gpuToolData)
		if strings.TrimSpace(data.Bottleneck) != "" && !strings.Contains(strings.ToLower(data.Bottleneck), "no dominant") {
			upsertHypothesis(state, "h-gpu", data.Bottleneck, 0.10, "GPU telemetry points to a concrete device-side bottleneck")
		}
	case ToolKnowledge, ToolRAGQuery, ToolHistoricalIncident, ToolRunbookRetrieval, ToolSimilarCase:
		data, _ := result.Data.(knowledgeToolData)
		if len(data.Hits) > 0 && len(state.hypotheses) > 0 {
			recordHypothesisConfidence(state, 0, 0.04, "retrieved runbook or prior case supports the current leading hypothesis")
		}
	}
	rerankHypotheses(state)
}

func rerankHypotheses(state *workflowState) {
	if state == nil {
		return
	}
	storageWeight, cpuWeight := dominantResourceSignalWeights(state)
	directProcessAttribution := false
	for _, hypothesis := range state.hypotheses {
		if isProcessAttributionHypothesis(hypothesis) {
			directProcessAttribution = true
			break
		}
	}
	for i := range state.hypotheses {
		title := strings.ToLower(strings.TrimSpace(state.hypotheses[i].Title))
		for _, link := range state.changeLinks {
			if strings.Contains(title, strings.ToLower(strings.TrimSpace(link.Category))) || strings.Contains(title, strings.ToLower(strings.TrimSpace(link.HypothesisHint))) {
				state.hypotheses[i].Confidence = clamp01(state.hypotheses[i].Confidence + 0.04*link.CorrelationScore)
			}
		}
		switch {
		case !directProcessAttribution && storageWeight > 0 && (strings.Contains(title, "storage") || strings.Contains(title, " io ") || strings.HasSuffix(title, " io") || strings.Contains(title, "disk")):
			boost := 0.04
			if storageWeight >= maxFloat(cpuWeight*0.85, 0.18) {
				boost = 0.10
			}
			state.hypotheses[i].Confidence = clamp01(state.hypotheses[i].Confidence + boost)
		case !directProcessAttribution && cpuWeight > 0 && strings.Contains(title, "cpu scheduling") && !strings.Contains(title, " in ") && storageWeight >= cpuWeight*1.05 && storageWeight >= 0.18:
			state.hypotheses[i].Confidence = clamp01(state.hypotheses[i].Confidence - 0.08)
		}
		// Direct, entity-level corroboration should outrank correlated host
		// symptoms. The normal telemetry ceiling below still limits certainty.
		if strings.HasPrefix(state.hypotheses[i].ID, "h-process-cpu-") {
			state.hypotheses[i].Confidence = maxFloat(state.hypotheses[i].Confidence, 0.96)
		}
	}
	ceiling := telemetryConfidenceCeiling(state.telemetryQuality)
	if ceiling < 1 {
		reason := firstNonEmpty(telemetryQualityReason(state.telemetryQuality), "telemetry quality limited hypothesis certainty")
		for i := range state.hypotheses {
			if state.hypotheses[i].Confidence > ceiling {
				recordHypothesisConfidence(state, i, ceiling-state.hypotheses[i].Confidence, reason)
			}
		}
	}
	sort.Slice(state.hypotheses, func(i, j int) bool {
		if state.hypotheses[i].Confidence == state.hypotheses[j].Confidence {
			return state.hypotheses[i].Title < state.hypotheses[j].Title
		}
		return state.hypotheses[i].Confidence > state.hypotheses[j].Confidence
	})
	if len(state.hypotheses) > state.engine.cfg.MaxHypotheses {
		state.hypotheses = state.hypotheses[:state.engine.cfg.MaxHypotheses]
	}
	for i := range state.hypotheses {
		state.hypotheses[i].Rank = i + 1
	}
}

func dominantResourceSignalWeights(state *workflowState) (storageWeight, cpuWeight float64) {
	if state == nil {
		return 0, 0
	}
	for _, signal := range state.riskSignals {
		if !signal.Triggered {
			continue
		}
		id := strings.ToLower(strings.TrimSpace(signal.ID))
		switch {
		case strings.Contains(id, "io_latency"), strings.Contains(id, "io_pressure"), strings.Contains(id, "disk"):
			storageWeight += signal.Score
		case strings.Contains(id, "cpu"):
			cpuWeight += signal.Score
		}
	}
	return storageWeight, cpuWeight
}

func hypothesisTitleForChangeCategory(category string) string {
	switch strings.ToLower(strings.TrimSpace(category)) {
	case "deployment":
		return "recent deployment/regression"
	case "config":
		return "configuration drift or parameter regression"
	case "driver":
		return "driver or runtime mismatch"
	case "feature_flag":
		return "feature-flag or experiment regression"
	case "infrastructure":
		return "node runtime or infrastructure regression"
	default:
		return "change-linked regression"
	}
}

func hypothesisTitleForAdaptiveBaseline(insight AdaptiveBaselineInsight) string {
	switch strings.ToLower(strings.TrimSpace(insight.Dimension)) {
	case "gpu":
		return "gpu saturation or cross-layer contention"
	case "network":
		return "network congestion or retransmit pressure"
	case "disk_io":
		return "storage or IO amplification"
	case "memory":
		return "memory pressure or cache churn"
	default:
		return "cpu or scheduler contention"
	}
}

func recordHypothesisConfidence(state *workflowState, index int, delta float64, reason string) {
	if state == nil || index < 0 || index >= len(state.hypotheses) {
		return
	}
	old := state.hypotheses[index].Confidence
	next := clamp01(old + delta)
	if next == old {
		return
	}
	state.hypotheses[index].Confidence = next
	action := "confidence_increased"
	if delta < 0 {
		action = "confidence_decreased"
	}
	state.hypothesisUpdates = append(state.hypothesisUpdates, HypothesisUpdate{
		Timestamp:     time.Now().UTC(),
		HypothesisID:  state.hypotheses[index].ID,
		Action:        action,
		OldConfidence: old,
		NewConfidence: next,
		Reason:        reason,
	})
}

func upsertHypothesis(state *workflowState, id, title string, delta float64, description string) {
	if state == nil || title == "" {
		return
	}
	for i := range state.hypotheses {
		if strings.EqualFold(strings.TrimSpace(state.hypotheses[i].Title), strings.TrimSpace(title)) || strings.EqualFold(strings.TrimSpace(state.hypotheses[i].ID), strings.TrimSpace(id)) {
			if description != "" {
				state.hypotheses[i].Description = description
			}
			recordHypothesisConfidence(state, i, delta, description)
			return
		}
	}
	confidence := clamp01(maxFloat(delta, 0.45))
	state.hypotheses = append(state.hypotheses, RCAHypothesis{
		ID:          firstNonEmpty(id, fmt.Sprintf("h-%s", sanitizeID(title))),
		Title:       title,
		Confidence:  confidence,
		Description: description,
	})
	state.hypothesisUpdates = append(state.hypothesisUpdates, HypothesisUpdate{
		Timestamp:     time.Now().UTC(),
		HypothesisID:  firstNonEmpty(id, fmt.Sprintf("h-%s", sanitizeID(title))),
		Action:        "created",
		OldConfidence: 0,
		NewConfidence: confidence,
		Reason:        description,
	})
}

func decayHypothesisByKeyword(state *workflowState, keyword string, delta float64, reason string) {
	if state == nil {
		return
	}
	keyword = strings.ToLower(strings.TrimSpace(keyword))
	for i := range state.hypotheses {
		if strings.Contains(strings.ToLower(state.hypotheses[i].Title), keyword) {
			recordHypothesisConfidence(state, i, -mathAbs(delta), reason)
		}
	}
}

func dedupeHypotheses(in []RCAHypothesis) []RCAHypothesis {
	if len(in) == 0 {
		return nil
	}
	out := make([]RCAHypothesis, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, item := range in {
		key := strings.ToLower(strings.TrimSpace(item.Title))
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(item.ID))
		}
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			for idx := range out {
				existingKey := strings.ToLower(strings.TrimSpace(out[idx].Title))
				if existingKey == "" {
					existingKey = strings.ToLower(strings.TrimSpace(out[idx].ID))
				}
				if existingKey != key {
					continue
				}
				if item.Confidence > out[idx].Confidence {
					out[idx].Confidence = item.Confidence
				}
				if len(strings.TrimSpace(item.Description)) > len(strings.TrimSpace(out[idx].Description)) {
					out[idx].Description = item.Description
				}
				if out[idx].ID == "" {
					out[idx].ID = item.ID
				}
				out[idx].EvidenceIDs = dedupeStrings(append(out[idx].EvidenceIDs, item.EvidenceIDs...))
				out[idx].ContradictingEvidenceIDs = dedupeStrings(append(out[idx].ContradictingEvidenceIDs, item.ContradictingEvidenceIDs...))
				break
			}
			continue
		}
		seen[key] = struct{}{}
		out = append(out, item)
	}
	return out
}

func hasTriggeredRiskSignalLike(state *workflowState, needles ...string) bool {
	if state == nil {
		return false
	}
	for _, signal := range state.riskSignals {
		if !signal.Triggered || signal.Score <= 0 {
			continue
		}
		id := strings.ToLower(strings.TrimSpace(signal.ID))
		name := strings.ToLower(strings.TrimSpace(signal.Name))
		for _, needle := range needles {
			needle = strings.ToLower(strings.TrimSpace(needle))
			if needle != "" && (strings.Contains(id, needle) || strings.Contains(name, needle)) {
				return true
			}
		}
	}
	return false
}

func hasMetricLike(state *workflowState, needle string) bool {
	if state == nil || state.metricsData.Node == nil {
		return false
	}
	needle = strings.ToLower(strings.TrimSpace(needle))
	for name := range state.metricsData.Node.Metrics {
		if strings.Contains(strings.ToLower(name), needle) {
			return true
		}
	}
	return false
}

func topHypothesisConfidence(hypotheses []RCAHypothesis) float64 {
	if len(hypotheses) == 0 {
		return 0
	}
	return hypotheses[0].Confidence
}

func evidenceIDsFromTopHypotheses(hypotheses []RCAHypothesis, limit int) []string {
	out := make([]string, 0, limit*3)
	for _, hypothesis := range hypotheses {
		out = append(out, hypothesis.EvidenceIDs...)
		if limit > 0 && len(out) >= limit*3 {
			break
		}
	}
	out = dedupeStrings(out)
	if limit > 0 && len(out) > limit*3 {
		out = out[:limit*3]
	}
	return out
}

func unresolvedGapsFromState(state *workflowState) []string {
	if state == nil {
		return nil
	}
	gaps := make([]string, 0, 8)
	if len(state.hypotheses) == 0 {
		gaps = append(gaps, "no ranked hypothesis reached the evidence threshold")
	} else if state.hypotheses[0].Confidence < 0.55 {
		gaps = append(gaps, "top hypothesis confidence remains below 0.55")
	}
	requiredPlanned, requiredVerified := summarizeRequiredPlanSteps(state.planSteps)
	if requiredPlanned > requiredVerified {
		gaps = append(gaps, fmt.Sprintf("%d required plan steps were not verified", requiredPlanned-requiredVerified))
	}
	if len(state.retrievedDocs) == 0 {
		gaps = append(gaps, "RAG retrieval did not return corroborating evidence")
	}
	gaps = append(gaps, state.evidenceGapState.MissingEvidence...)
	gaps = append(gaps, state.evidenceGapState.EvidenceGoalsStillUnmet...)
	if state.sceneClassification.SceneFamily == "" || state.sceneClassification.Confidence < 0.55 {
		gaps = append(gaps, "scene classification remains weak")
	}
	gaps = append(gaps, state.validationReport.UnresolvedUncertainty...)
	return dedupeStrings(append(gaps, workflowLimitations(state)...))
}

func derefProposedActions(in []*ProposedAction) []ProposedAction {
	if len(in) == 0 {
		return nil
	}
	out := make([]ProposedAction, 0, len(in))
	for _, item := range in {
		if item == nil {
			continue
		}
		out = append(out, *item)
	}
	return out
}

func recommendationSummariesByCategory(recs []WorkflowRecommendation, category string, limit int) []string {
	out := make([]string, 0, limit)
	for _, rec := range recs {
		if category != "" && !strings.EqualFold(strings.TrimSpace(rec.Category), strings.TrimSpace(category)) {
			continue
		}
		out = append(out, rec.Summary)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return dedupeStrings(out)
}

func shouldStopPlanLoop(state *workflowState) (bool, string) {
	if state == nil {
		return false, ""
	}
	if len(state.hypotheses) > 0 && state.hypotheses[0].Confidence >= 0.82 && state.stepsVerified >= 2 {
		return true, "enough evidence collected"
	}
	if state.stepsExecuted >= 2 && (len(state.hypotheses) == 0 || state.hypotheses[0].Confidence < 0.28) {
		return true, "confidence remained too low"
	}
	return false, ""
}

func mathAbs(value float64) float64 {
	if value < 0 {
		return -value
	}
	return value
}
