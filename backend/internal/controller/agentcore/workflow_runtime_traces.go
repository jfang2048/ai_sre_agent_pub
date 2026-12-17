package agent

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	evidencev1 "github.com/jfang2048/ai_sre_agent_pub/internal/controller/evidence"
	"github.com/jfang2048/ai_sre_agent_pub/internal/controller/tracequery"
)

// SetRuntimeTraceProvider installs the controller's optional read-only provider
// during initialization, before handing the workflow engine to HTTP handlers.
func (e *WorkflowEngine) SetRuntimeTraceProvider(provider *tracequery.Jaeger) {
	e.runtimeTraces = provider
}

func (e *WorkflowEngine) collectRuntimeTraces(ctx context.Context, state *workflowState) {
	if e.runtimeTraces == nil {
		return
	}
	anchor, ok := e.runtimeTraces.Anchor(state.collectorID)
	state.runtimeTraceAnchor = anchor
	if !ok {
		state.runtimeTrace = &tracequery.Report{Status: "unmapped_collector"}
		return
	}
	report, err := e.runtimeTraces.Observe(ctx, tracequery.Request{
		CollectorID: state.collectorID, Start: state.now.Add(-state.window), End: state.now, MaxResults: 64,
	})
	if err != nil {
		// Redact request URLs and backend bodies from workflow outputs. The
		// transport returns a bounded taxonomy with no data-dependent text.
		e.logger.Debug("runtime dependency trace observation unavailable")
		report = tracequery.Report{Status: "unavailable"}
	}
	state.runtimeTrace = &report
}

func runtimeTraceSnapshot(report *tracequery.Report) TopologySnapshot {
	snapshot := TopologySnapshot{Source: tracequery.Source}
	for service, anomaly := range report.Anomalies {
		if anomaly.Onset == nil {
			continue
		}
		snapshot.Nodes = append(snapshot.Nodes, TopologyNode{
			ID: service.ID(), Cluster: service.Cluster, Namespace: service.Namespace, Name: service.Name, Type: "service",
			Anomaly: &TopologyAnomaly{Onset: anomaly.Onset.FirstElevatedAt, EvidenceID: anomaly.ID, Summary: service.ID()},
		})
	}
	for _, dep := range report.Dependencies {
		callee := report.Anomalies[dep.Callee].Onset
		caller := report.Anomalies[dep.Caller].Onset
		if dep.Freshness == "fresh" && len(dep.Support) > 0 && callee != nil && caller != nil &&
			!dep.FirstCallerCompletion.Before(caller.FirstElevatedAt) && !dep.FirstCalleeCompletion.Before(callee.FirstElevatedAt) &&
			tracequery.StrictlyPrecedes(*callee, *caller, report.ClockSkew) {
			snapshot.Edges = append(snapshot.Edges, TopologyEdge{
				Source: dep.Caller.ID(), Target: dep.Callee.ID(), Kind: "calls", Weight: 1,
				EvidenceID: dep.ID, ObservedAt: dep.SupportAt,
			})
		}
	}
	return snapshot
}

func causalPathAlternatives(state *workflowState) []CausalPathHypothesis {
	if state.runtimeTrace == nil || len(state.causal.Candidates) < 2 {
		return nil
	}
	var out []CausalPathHypothesis
	for _, candidate := range state.causal.Candidates[1:] {
		if len(candidate.CauseEvidenceIDs) > 0 {
			out = append(out, CausalPathHypothesis{candidate.NodeID, candidate.CausePath, candidate.CauseEvidenceIDs})
		}
	}
	return out
}

func runtimeTraceEvidence(state *workflowState) []evidencev1.Record {
	report := state.runtimeTrace
	if report == nil {
		return nil
	}
	provenance := workflowEvidenceProvenance(state, tracequery.Source, ToolTopology, "external_observation")
	var out []evidencev1.Record
	existing := make(map[string]bool, len(state.evidence))
	for _, record := range state.evidence {
		if record.Source != tracequery.Source {
			existing[record.ID] = true
		}
	}
	for _, dep := range report.Dependencies {
		id := causalEvidenceID(tracequery.Source, dep.ID)
		if existing[id] {
			continue
		}
		attrs := map[string]string{
			"dependency.caller": dep.Caller.ID(), "dependency.callee": dep.Callee.ID(),
			"quality": dep.Quality, "freshness": dep.Freshness,
			"dependency.kind": "paired_sync_call", "trusted_deployment": report.TrustDomain,
			"coverage": "sampled traces; not a population rate", "paired_attempts": strconv.Itoa(dep.Attempts),
			"sampled_requests": strconv.Itoa(dep.Requests), "latency_observations": strconv.Itoa(dep.LatencySamples),
			"status_observations": strconv.Itoa(dep.StatusKnown),
			"window.start":        report.WindowStart.Format(time.RFC3339Nano), "window.end": report.WindowEnd.Format(time.RFC3339Nano),
			"clock_skew_tolerance": report.ClockSkew.String(),
		}
		if !dep.SupportAt.IsZero() {
			attrs["propagation.witness_at"] = dep.SupportAt.Format(time.RFC3339Nano)
			attrs["propagation.first_caller_completion"] = dep.FirstCallerCompletion.Format(time.RFC3339Nano)
			attrs["propagation.first_callee_completion"] = dep.FirstCalleeCompletion.Format(time.RFC3339Nano)
		}
		if dep.Errors != nil {
			attrs["observed_errors"] = strconv.Itoa(*dep.Errors)
		}
		if dep.P95 != nil {
			attrs["sample_p95_ms"] = strconv.FormatFloat(*dep.P95, 'f', 3, 64)
		}
		out = append(out, evidencev1.Record{
			ID: id, Kind: "runtime_dependency", Category: "trace", Timestamp: dep.ObservedAt,
			Summary: fmt.Sprintf("sampled application calls: %s to %s", dep.Caller.ID(), dep.Callee.ID()),
			Subject: traceSubject(dep.Caller), Attributes: attrs, Provenance: provenance,
			RawReferences: spanReferences(append(slices.Clone(dep.Support), dep.References...)),
		})
	}
	for service, anomaly := range report.Anomalies {
		id := causalEvidenceID(tracequery.Source, anomaly.ID)
		if existing[id] || anomaly.Onset == nil {
			continue
		}
		onset := anomaly.Onset
		out = append(out, evidencev1.Record{
			ID: id, Kind: "trace_latency_observation", Category: "trace", Timestamp: onset.FirstElevatedAt,
			Summary: "estimated request latency transition interval for " + service.ID(),
			Subject: traceSubject(service), Provenance: provenance, RawReferences: spanReferences(onset.References),
			MetricName: "server_request_duration_ms", Value: evidencev1.Float64Ptr(onset.ObservedMS),
			Baseline: evidencev1.Float64Ptr(onset.BaselineMS),
			Attributes: map[string]string{
				"trusted_deployment":   report.TrustDomain,
				"detection_method":     "reference_median_and_two_elevated_completions",
				"last_normal_at":       onset.LastNormalAt.Format(time.RFC3339Nano),
				"first_elevated_at":    onset.FirstElevatedAt.Format(time.RFC3339Nano),
				"sampling_resolution":  onset.FirstElevatedAt.Sub(onset.LastNormalAt).String(),
				"uncertainty":          "interval_between_sampled_completions",
				"clock_skew_tolerance": report.ClockSkew.String(),
			},
		})
	}
	slices.SortFunc(out, func(a, b evidencev1.Record) int {
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
	return out
}

func traceSubject(service tracequery.Service) *evidencev1.Subject {
	return &evidencev1.Subject{Entity: service.ID(), Scope: "service", Cluster: service.Cluster, Namespace: service.Namespace, Service: service.Name}
}

func spanReferences(spans []tracequery.SpanRef) []evidencev1.RawReference {
	seen := make(map[tracequery.SpanRef]bool, len(spans))
	out := make([]evidencev1.RawReference, 0, len(spans))
	for _, span := range spans {
		if !seen[span] {
			out = append(out, evidencev1.RawReference{Kind: "otel_span", ID: span.TraceID + "/" + span.SpanID})
			seen[span] = true
		}
	}
	return out
}
