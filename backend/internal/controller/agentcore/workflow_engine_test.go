package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jfang2048/ai_sre_agent_pub/internal/controller/ingest"
	"github.com/jfang2048/ai_sre_agent_pub/internal/controller/logindex"
	telemetryv1 "github.com/jfang2048/ai_sre_agent_pub/pkg/telemetry/v1"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestEvaluateJointRiskDetectsCooccurrence(t *testing.T) {
	store := ingest.NewMemoryStore()
	index := logindex.NewIndex(logindex.DefaultConfig())
	seedAgentWorkflowData(t, store, index, "collector-joint-risk")

	cfg := DefaultWorkflowConfig()
	cfg.DefaultWindow = 50 * time.Minute
	engine := NewWorkflowEngine(cfg, store, index, nil, zap.NewNop())
	engine.SetKnowledgeBase(newWorkflowTestKnowledgeBase(t))

	report, err := engine.EvaluateJointRisk(context.Background(), WorkflowRequest{
		CollectorID: "collector-joint-risk",
		Window:      50 * time.Minute,
		Trigger:     "anomaly",
	})
	require.NoError(t, err)
	require.NotEmpty(t, report.WorkflowID)
	require.Equal(t, "collector-joint-risk", report.CollectorID)
	require.NotEmpty(t, report.Signals)
	require.NotEmpty(t, report.ScopeRisks)
	require.NotEmpty(t, report.Series)
	require.NotEmpty(t, report.BehavioralAssessments)
	require.NotEmpty(t, report.Recommendations)
	require.NotEmpty(t, report.Stages)
	require.NotEmpty(t, report.ToolCalls)
	require.True(t, strings.Contains(strings.ToLower(report.ActionableWhy), "co-occurred") || len(report.Cooccurrences) > 0)
	require.NotEqual(t, "", report.Insights.Mode)
	recommendationText := strings.ToLower(strings.Join(recommendationSummaries(report.Recommendations), " | "))
	require.Contains(t, recommendationText, "trend")
	require.True(t, strings.Contains(recommendationText, "weak-signal") || strings.Contains(recommendationText, "cluster"))
}

func TestCallToolAuditsNormalizedOutcome(t *testing.T) {
	engine := NewWorkflowEngine(DefaultWorkflowConfig(), ingest.NewMemoryStore(), logindex.NewIndex(logindex.DefaultConfig()), nil, zap.NewNop())
	engine.tools = newWorkflowToolManager(zap.NewNop(), &mockTool{name: "metrics_like", deterministic: true})
	state := engine.newWorkflowState("rca", WorkflowRequest{CollectorID: "collector-a", Window: 5 * time.Minute})

	_, err := state.callTool(context.Background(), "context_gathering", "metrics_like", map[string]string{"query": "cpu pressure"})
	require.NoError(t, err)

	audits := engine.AuditRecords(10, state.workflowID)
	require.NotEmpty(t, audits)
	require.Equal(t, WorkflowToolOutcomeReadOnlySuccess, audits[0].Status)
	require.Equal(t, WorkflowToolOutcomeReadOnlySuccess, audits[0].Outcome)
	require.Equal(t, "success", audits[0].ToolCallStatus)
	require.Equal(t, "success", audits[0].DetailStatus)
	require.Equal(t, ToolName("metrics_like"), audits[0].SelectedSkill)
	require.Equal(t, "allowed", audits[0].PolicyVerdict)
	require.NotEmpty(t, audits[0].EvidenceIDs)
	require.NotEmpty(t, audits[0].CorrelationID)
}

func TestDeterministicPipelineStagesPersistCanonicalOutcome(t *testing.T) {
	engine := NewWorkflowEngine(DefaultWorkflowConfig(), ingest.NewMemoryStore(), logindex.NewIndex(logindex.DefaultConfig()), nil, zap.NewNop())
	state := engine.newWorkflowState("rca", WorkflowRequest{CollectorID: "collector-a", Window: 5 * time.Minute})

	pipeline := deterministicPipeline{
		name: "rca",
		steps: []pipelineStep{
			{name: "context_gathering", run: func(context.Context, *workflowState) error { return nil }},
		},
	}

	require.NoError(t, pipeline.run(context.Background(), state))
	require.Len(t, state.stages, 1)
	require.Equal(t, WorkflowToolOutcomeExecutedSuccess, state.stages[0].Status)
	require.Equal(t, WorkflowToolOutcomeExecutedSuccess, state.stages[0].Outcome)
	require.Equal(t, "completed", state.stages[0].DetailStatus)

	audits := engine.AuditRecords(10, state.workflowID)
	require.NotEmpty(t, audits)
	require.Equal(t, "stage.completed", audits[0].Action)
	require.Equal(t, WorkflowToolOutcomeExecutedSuccess, audits[0].Status)
	require.Equal(t, WorkflowToolOutcomeExecutedSuccess, audits[0].Outcome)
	require.Equal(t, "success", audits[0].DetailStatus)
}

func TestDeterministicPipelinePersistsDurableStageLifecycle(t *testing.T) {
	cfg := DefaultWorkflowConfig()
	cfg.WorkflowDataPath = t.TempDir()
	cfg.WorkflowStorePath = filepath.Join(cfg.WorkflowDataPath, "workflow_runs.db")
	engine := NewWorkflowEngine(cfg, ingest.NewMemoryStore(), logindex.NewIndex(logindex.DefaultConfig()), nil, zap.NewNop())
	state := engine.newWorkflowState("rca", WorkflowRequest{CollectorID: "collector-a", Window: 5 * time.Minute})

	run, err := engine.orchestrator.StartRun(context.Background(), state.workflowID, "rca", state.collectorID)
	require.NoError(t, err)
	state.durableRun = run

	pipeline := deterministicPipeline{
		name: "rca",
		steps: []pipelineStep{
			{name: "context_gathering", run: func(context.Context, *workflowState) error { return nil }},
			{name: "llm_analysis", run: func(context.Context, *workflowState) error { return fmt.Errorf("llm output rejected") }},
		},
	}

	err = pipeline.run(context.Background(), state)
	require.EqualError(t, err, "llm output rejected")

	run, err = engine.orchestrator.GetRun(context.Background(), state.workflowID)
	require.NoError(t, err)
	require.Equal(t, "llm_analysis", run.CurrentStage)
	require.Equal(t, "llm_analysis", run.CurrentStep)
	require.Len(t, run.Events, 5)
	require.Equal(t, "run_started", run.Events[0].Type)
	require.Equal(t, "stage_started", run.Events[1].Type)
	require.Equal(t, "context_gathering", run.Events[1].Payload["stage"])
	require.Equal(t, "stage_completed", run.Events[2].Type)
	require.Equal(t, "stage_started", run.Events[3].Type)
	require.Equal(t, "llm_analysis", run.Events[3].Payload["stage"])
	require.Equal(t, "stage_failed", run.Events[4].Type)
	require.Equal(t, "llm_analysis", run.Events[4].Payload["stage"])
	require.Equal(t, WorkflowToolOutcomeExecutedFailure, run.Events[4].Payload["status"])
}

func TestBuildRCAWorkflowProducesStructuredHypothesesAndEvidence(t *testing.T) {
	store := ingest.NewMemoryStore()
	index := logindex.NewIndex(logindex.DefaultConfig())
	seedAgentWorkflowData(t, store, index, "collector-rca")

	cfg := DefaultWorkflowConfig()
	cfg.DefaultWindow = 50 * time.Minute
	cfg.WorkflowDataPath = t.TempDir()
	cfg.WorkflowStorePath = filepath.Join(cfg.WorkflowDataPath, "workflow_runs.db")
	engine := NewWorkflowEngine(cfg, store, index, nil, zap.NewNop())
	engine.SetKnowledgeBase(newWorkflowTestKnowledgeBase(t))

	report, err := engine.BuildRCAWorkflow(context.Background(), WorkflowRequest{
		CollectorID: "collector-rca",
		Window:      50 * time.Minute,
		Trigger:     "incident_alert",
	})
	require.NoError(t, err)
	require.NotEmpty(t, report.WorkflowID)
	require.Equal(t, "collector-rca", report.CollectorID)
	require.NotEmpty(t, report.Context.TopMetrics)
	require.NotEmpty(t, report.Hypotheses)
	require.NotEmpty(t, report.Evidence)
	require.Equal(t, "ai_sre_agent/evidence/v1", report.EvidenceSchemaVersion)
	require.NotEmpty(t, report.NormalizedEvidence)
	require.NotEmpty(t, report.Recommendations)
	require.NotEmpty(t, report.ToolCalls)
	require.NotEmpty(t, report.Stages)
	require.NotEmpty(t, report.Reproducibility)
	require.NotEmpty(t, report.AgentLoop.PlanSteps)
	require.NotEmpty(t, report.StructuredReport.Timeline)
	require.NotEmpty(t, report.StructuredReport.SupportingSignals)
	require.NotEmpty(t, report.SynthesizedIncident.GroupedSignals)
	require.NotEmpty(t, report.SynthesizedIncident.ImpactedScope)
	require.NotEmpty(t, report.ProposedActions)
	require.NotEmpty(t, report.TraceID)
	require.NotEmpty(t, report.ChangeLinks)
	require.NotEmpty(t, report.BehavioralAssessments)
	require.NotEmpty(t, report.AdaptiveBaselines)
	require.Empty(t, report.SuspectedRootCauseEntity, "low-confidence hypotheses must remain unclaimed as root causes")
	require.Empty(t, report.StructuredReport.CausalPath, "host metrics and a recent deployment do not establish service propagation")
	require.Empty(t, report.CausalPathEvidenceIDs)
	require.NotEmpty(t, report.StructuredReport.EvidenceProvenance)
	require.NotEmpty(t, report.StructuredReport.Uncertainty)
	require.Equal(t, "analysis_agent", report.AnalysisHandoff.Agent)
	require.Equal(t, "validation_action_agent", report.Validation.Agent)
	require.NotEmpty(t, report.AnalysisHandoff.HypothesisPackets)
	require.NotEmpty(t, report.AnalysisHandoff.ImpactedScope)
	require.NotEmpty(t, report.AnalysisHandoff.BoundedActionCandidates)
	require.NotEmpty(t, report.AnalysisHandoff.SuggestedValidationTargets)
	require.NotEmpty(t, report.MessageManifestPath)
	require.NotEmpty(t, report.MessageHistory)
	require.NotNil(t, report.LatestAnalysisHandoffMessage)
	require.NotNil(t, report.LatestValidationRequestMessage)
	require.NotNil(t, report.LatestValidationResultMessage)
	require.NotEmpty(t, report.Validation.Results)
	require.NotEmpty(t, report.Validation.LoopRecords)
	require.NotEmpty(t, report.Validation.ActionCandidates)
	require.NotNil(t, report.Validation.PostActionValidation)
	require.NotNil(t, report.Validation.SourceAnalysisMessage)
	require.NotNil(t, report.Validation.SourceValidationRequest)
	require.NotNil(t, report.Validation.ResultMessage)
	require.Equal(t, report.LatestAnalysisHandoffMessage.MessageID, report.Validation.SourceAnalysisMessage.MessageID)
	require.Equal(t, report.LatestValidationRequestMessage.MessageID, report.Validation.SourceValidationRequest.MessageID)
	require.Equal(t, report.LatestValidationResultMessage.MessageID, report.Validation.ResultMessage.MessageID)
	require.True(t, strings.Contains(strings.ToLower(report.Validation.PostActionValidation.Summary), "no live state change was applied"))
	require.Equal(t, report.AnalysisHandoff.CollectorID, report.CollectorID)
	require.Equal(t, "bounded_react", report.AgentLoop.Mode)
	require.NotNil(t, report.MessageHistoryArtifact)
	require.NotNil(t, report.EvidencePackageArtifact)

	hasEvidenceLinked := false
	for _, hypothesis := range report.Hypotheses {
		if len(hypothesis.EvidenceIDs) > 0 {
			hasEvidenceLinked = true
			break
		}
	}
	require.True(t, hasEvidenceLinked)
	require.True(t, len(report.UnresolvedGaps) >= 0)

	foundKinds := map[string]bool{}
	for _, item := range report.NormalizedEvidence {
		require.Equal(t, "ai_sre_agent/evidence/v1", item.SchemaVersion)
		foundKinds[item.Kind] = true
	}
	require.True(t, foundKinds["host_inventory"])
	require.True(t, foundKinds["knowledge_hit"])
	require.True(t, foundKinds["runtime_event"] || foundKinds["security_finding"])
	require.True(t, foundKinds["remediation_plan"])

	audits := engine.AuditRecords(200, report.WorkflowID)
	require.NotEmpty(t, audits)

	trace, ok := engine.traceStore.GetTrace(report.TraceID)
	require.True(t, ok)
	require.NotNil(t, trace.ReasoningReview)
	require.NotEmpty(t, trace.ReasoningReview.Final.Plan)
	require.Equal(t, report.EvidenceSchemaVersion, trace.EvidenceSchemaVersion)
	require.NotEmpty(t, trace.NormalizedEvidence)
	require.NotEmpty(t, report.EvidencePackagePath)

	rawEvidence, err := engine.ReadArtifact(context.Background(), report.EvidencePackageArtifact)
	require.NoError(t, err)
	require.Contains(t, string(rawEvidence), report.WorkflowID)
	require.Contains(t, string(rawEvidence), "\"analysis_handoff\"")
	require.Contains(t, string(rawEvidence), "\"validation\"")
	require.Contains(t, string(rawEvidence), "\"post_action_validation\"")
	require.Contains(t, string(rawEvidence), "\"message_manifest_path\"")
	require.Contains(t, string(rawEvidence), "\"message_history\"")

	var evidencePkg workflowEvidencePackage
	require.NoError(t, json.Unmarshal(rawEvidence, &evidencePkg))
	require.Equal(t, report.MessageManifestPath, evidencePkg.MessageManifestPath)
	require.NotNil(t, evidencePkg.MessageHistoryArtifact)
	require.NotNil(t, evidencePkg.MessageHistory)
	require.NotEmpty(t, evidencePkg.MessageHistory.Messages)
	require.Equal(t, report.LatestAnalysisHandoffMessage.MessageID, evidencePkg.MessageHistory.Messages[0].MessageID)

	run, err := engine.DurableRun(context.Background(), report.WorkflowID)
	require.NoError(t, err)
	require.Equal(t, RunStatusCompleted, run.Status)
	require.Equal(t, "collector-rca", run.Request.CollectorID)
	require.NotEmpty(t, run.ToolCalls)
	require.NotEmpty(t, run.Steps)
	require.NotNil(t, run.WorldModel)
	require.NotNil(t, run.EvidencePackage)
	require.NotNil(t, run.MessageHistoryArtifact)
	require.Equal(t, report.EvidencePackagePath, run.EvidencePackage.Path)
	require.NotEmpty(t, run.MemoryRecords)
	require.NotEmpty(t, run.MemoryRecordArtifacts)
	require.NotEmpty(t, run.Events)
	require.NotNil(t, run.AnalysisHandoff)
	require.NotNil(t, run.Validation)
	require.NotEmpty(t, run.ValidationLoops)
	require.NotEmpty(t, run.MessageManifestPath)
	require.NotEmpty(t, run.MessageHistory)
	require.NotNil(t, run.LatestAnalysisHandoffMessage)
	require.NotNil(t, run.LatestValidationRequestMessage)
	require.NotNil(t, run.LatestValidationResultMessage)
	require.Equal(t, "analysis_agent", run.AnalysisHandoff.Agent)
	require.Equal(t, "validation_action_agent", run.Validation.Agent)
	require.NotNil(t, run.Validation.SourceAnalysisMessage)
	require.NotNil(t, run.Validation.SourceValidationRequest)
	require.NotNil(t, run.Validation.ResultMessage)
	require.Equal(t, run.LatestAnalysisHandoffMessage.MessageID, run.Validation.SourceAnalysisMessage.MessageID)
	require.Equal(t, run.LatestValidationRequestMessage.MessageID, run.Validation.SourceValidationRequest.MessageID)
	require.Equal(t, run.LatestValidationResultMessage.MessageID, run.Validation.ResultMessage.MessageID)
	require.NotEmpty(t, run.AnalysisHandoff.HypothesisPackets)
	require.NotEmpty(t, run.Validation.ActionCandidates)
	if run.Validation.Governance != nil && run.Validation.SelectedActionContract != nil {
		require.NotEmpty(t, run.Validation.Governance.StepID)
		foundGuardedStep := false
		for _, step := range run.Steps {
			if step.StepID != run.Validation.Governance.StepID {
				continue
			}
			foundGuardedStep = true
			require.NotNil(t, step.ActionContract)
			require.Equal(t, run.Validation.Governance.ExecutionCategory, step.ExecutionCategory)
			require.Equal(t, run.Validation.Governance.ActionContractID, step.ActionContract.ID)
		}
		require.True(t, foundGuardedStep)
	}
}

func TestBuildRCAWorkflowRetrievesIncidentMemoryOnSubsequentRun(t *testing.T) {
	store := ingest.NewMemoryStore()
	index := logindex.NewIndex(logindex.DefaultConfig())
	seedAgentWorkflowData(t, store, index, "collector-rca-memory")

	cfg := DefaultWorkflowConfig()
	cfg.DefaultWindow = 50 * time.Minute
	cfg.WorkflowDataPath = t.TempDir()
	cfg.WorkflowStorePath = filepath.Join(cfg.WorkflowDataPath, "workflow_runs.db")
	engine := NewWorkflowEngine(cfg, store, index, nil, zap.NewNop())
	engine.SetKnowledgeBase(newWorkflowTestKnowledgeBase(t))

	_, err := engine.BuildRCAWorkflow(context.Background(), WorkflowRequest{
		CollectorID: "collector-rca-memory",
		Window:      50 * time.Minute,
		Trigger:     "incident_alert_first",
	})
	require.NoError(t, err)

	second, err := engine.BuildRCAWorkflow(context.Background(), WorkflowRequest{
		CollectorID: "collector-rca-memory",
		Window:      50 * time.Minute,
		Trigger:     "incident_alert_second",
	})
	require.NoError(t, err)
	require.NotEmpty(t, second.IncidentMemoryMatches)
	require.Equal(t, "incident_memory", second.IncidentMemoryMatches[0].SourceType)
	require.NotEmpty(t, second.StructuredReport.IncidentMemoryMatches)
}

func TestEvaluateJointRiskDedupesIdenticalRequests(t *testing.T) {
	store := ingest.NewMemoryStore()
	index := logindex.NewIndex(logindex.DefaultConfig())
	seedAgentWorkflowData(t, store, index, "collector-joint-risk-dedupe")

	cfg := DefaultWorkflowConfig()
	cfg.RequestDedupeTTL = time.Minute
	engine := NewWorkflowEngine(cfg, store, index, nil, zap.NewNop())

	req := WorkflowRequest{
		CollectorID: "collector-joint-risk-dedupe",
		Window:      45 * time.Minute,
		Trigger:     "api_refresh",
	}
	first, err := engine.EvaluateJointRisk(context.Background(), req)
	require.NoError(t, err)
	second, err := engine.EvaluateJointRisk(context.Background(), req)
	require.NoError(t, err)

	require.Equal(t, first.WorkflowID, second.WorkflowID)
	reports := engine.JointRiskReports(10, "collector-joint-risk-dedupe")
	require.Len(t, reports, 1)
	audits := engine.AuditRecords(200, first.WorkflowID)
	require.NotEmpty(t, audits)
	require.Equal(t, "workflow.cache_hit", audits[0].Action)
}

func TestBuildRCAWorkflowDedupesIdenticalRequests(t *testing.T) {
	store := ingest.NewMemoryStore()
	index := logindex.NewIndex(logindex.DefaultConfig())
	seedAgentWorkflowData(t, store, index, "collector-rca-dedupe")

	cfg := DefaultWorkflowConfig()
	cfg.RequestDedupeTTL = time.Minute
	engine := NewWorkflowEngine(cfg, store, index, nil, zap.NewNop())

	req := WorkflowRequest{
		CollectorID: "collector-rca-dedupe",
		Window:      45 * time.Minute,
		Trigger:     "api_refresh",
	}
	first, err := engine.BuildRCAWorkflow(context.Background(), req)
	require.NoError(t, err)
	second, err := engine.BuildRCAWorkflow(context.Background(), req)
	require.NoError(t, err)

	require.Equal(t, first.WorkflowID, second.WorkflowID)
	require.Equal(t, first.IncidentID, second.IncidentID)
	require.Len(t, engine.RCAReports(10, "collector-rca-dedupe"), 1)
	require.Len(t, engine.IncidentReports(10, "", "collector-rca-dedupe"), 1)
	audits := engine.AuditRecords(200, first.WorkflowID)
	require.NotEmpty(t, audits)
	require.Equal(t, "workflow.cache_hit", audits[0].Action)
}

func TestBuildStructuredRCAReportMergesTimelineChronologically(t *testing.T) {
	base := time.Now().UTC()
	state := &workflowState{
		rca: RCAWorkflowReport{
			Anomalies: []string{"gpu latency spike"},
		},
		stages: []PipelineStageResult{
			{Name: "finalize", Summary: "done", CompletedAt: base.Add(3 * time.Minute)},
			{Name: "collect_signals", Summary: "collected", CompletedAt: base.Add(1 * time.Minute)},
		},
		planSteps: []AgentPlanStep{
			{Title: "Inspect hot process", Status: "verified", VerificationNote: "confirmed", CompletedAt: base.Add(2 * time.Minute)},
		},
	}

	report := buildStructuredRCAReport(state)
	require.Len(t, report.Timeline, 3)
	require.Equal(t, "collect_signals", report.Timeline[0].Phase)
	require.Equal(t, "plan_step", report.Timeline[1].Phase)
	require.Equal(t, "finalize", report.Timeline[2].Phase)
}

func TestEvaluateActionPolicyRequiresRollbackAndApproval(t *testing.T) {
	rec := WorkflowRecommendation{
		ID:               "contain-1",
		Category:         "probable_containment",
		Summary:          "Isolate noisy traffic source",
		Safe:             false,
		DryRunDefault:    true,
		RequiresApproval: true,
		Confidence:       0.81,
	}
	policy := EvaluateActionPolicy(rec, 0.81)
	require.Equal(t, "missing_rollback", policy.Status)
	require.Equal(t, "suggest_only", policy.ExecutionLevel)

	rec.RollbackHint = "remove temporary traffic rule"
	policy = EvaluateActionPolicy(rec, 0.81)
	require.Equal(t, "allowed_with_approval", policy.Status)
	require.True(t, policy.RequiresApproval)
	require.Equal(t, "approval_required", policy.ExecutionLevel)
}

func TestStepGuardedExecutionPlanKeepsImpactingActionsProposalOnlyByDefault(t *testing.T) {
	cfg := DefaultWorkflowConfig()
	cfg.WorkflowDataPath = t.TempDir()
	cfg.WorkflowStorePath = filepath.Join(cfg.WorkflowDataPath, "workflow_runs.db")
	engine := NewWorkflowEngine(cfg, ingest.NewMemoryStore(), logindex.NewIndex(logindex.DefaultConfig()), nil, zap.NewNop())

	state := &workflowState{
		engine:       engine,
		workflowID:   "wf-proposal-only",
		workflowType: "rca",
		collectorID:  "collector-a",
		now:          time.Now().UTC(),
		analysisHandoff: AnalysisHandoff{
			Agent: "analysis_agent",
			BoundedActionCandidates: []ValidationActionCandidate{{
				ID:                  "action-1",
				RecommendationID:    "rec-1",
				Category:            "probable_containment",
				ActionIntent:        "restart_workload",
				ActionCategory:      "containment",
				Summary:             "restart checkout pods",
				Scope:               "service:checkout",
				DryRunDefault:       true,
				RequiresApproval:    true,
				Reversible:          true,
				BlastRadiusEstimate: 1,
				BlastRadiusScope:    []string{"service:checkout"},
				RollbackContract: RollbackContract{
					Summary:    "restore previous replica set",
					Required:   true,
					Reversible: true,
				},
			}},
		},
		validationReport: ValidationActionReport{
			Agent:                      "validation_action_agent",
			ValidatedRecommendationIDs: []string{"rec-1"},
		},
	}

	require.NoError(t, engine.stepGuardedExecutionPlan(context.Background(), state))
	require.NotNil(t, state.validationReport.Governance)
	require.Equal(t, "proposal_only", state.validationReport.Governance.PolicyStatus)
	require.Equal(t, "impacting", state.validationReport.Governance.ActuatorSafetyTier)
	require.True(t, state.validationReport.Governance.ProposalOnly)
	require.False(t, state.validationReport.Governance.ExecutionEligible)
	require.Len(t, state.planSteps, 1)
	require.Equal(t, "proposal_only", state.planSteps[0].Status)
	require.NotNil(t, state.planSteps[0].OperatorHandoff)
	require.Equal(t, "awaiting_human_execution", state.planSteps[0].OperatorHandoff.Status)
	require.Contains(t, state.planSteps[0].OperatorHandoff.MissingInformation, "fresh pre-action service baseline")
	require.Nil(t, state.validationReport.BeforeActionSnapshot)
	require.NoError(t, engine.stepPostActionValidation(context.Background(), state))
	require.Equal(t, ValidationVerdictInsufficientEvidence, state.validationReport.PostActionValidation.Verdict)
	require.Equal(t, "awaiting_human_execution", state.validationReport.PostActionValidation.FallbackMode)

	for _, call := range state.toolCalls {
		require.NotEqual(t, ToolRemediation, call.Tool)
	}
}

func TestGuardedProposalCarriesFreshPreActionBaseline(t *testing.T) {
	now := time.Now().UTC()
	store := ingest.NewMemoryStore()
	store.StoreMetrics("collector-a", []*telemetryv1.Metric{
		{Name: "service_latency_p95_ms", Value: 1200, TimestampUnixNano: now.UnixNano()},
		{Name: "service_error_rate", Value: 0.08, TimestampUnixNano: now.UnixNano()},
	}, now)
	store.UpsertCollector(&telemetryv1.CollectorInfo{CollectorId: "collector-a"}, now)
	cfg := DefaultWorkflowConfig()
	cfg.WorkflowDataPath = t.TempDir()
	cfg.WorkflowStorePath = filepath.Join(cfg.WorkflowDataPath, "workflow_runs.db")
	engine := NewWorkflowEngine(cfg, store, logindex.NewIndex(logindex.DefaultConfig()), nil, zap.NewNop())
	state := &workflowState{
		engine: engine, workflowID: "wf-proposal-baseline", workflowType: "rca", collectorID: "collector-a", now: now,
		analysisHandoff: AnalysisHandoff{BoundedActionCandidates: []ValidationActionCandidate{{
			ID: "action-1", RecommendationID: "rec-1", Category: "probable_containment",
			ActionIntent: "restart_workload", Summary: "restart checkout pods", Scope: "service:checkout",
			RequiresApproval: true, DryRunDefault: true, Reversible: true,
			RollbackContract: RollbackContract{Summary: "restore previous replica set", Required: true, Reversible: true},
		}}},
		validationReport: ValidationActionReport{Agent: "validation_action_agent", ValidatedRecommendationIDs: []string{"rec-1"}},
	}

	require.NoError(t, engine.stepGuardedExecutionPlan(context.Background(), state))
	require.NotNil(t, state.validationReport.OperatorHandoff)
	require.Equal(t, "awaiting_human_execution", state.validationReport.OperatorHandoff.Status)
	require.Contains(t, state.validationReport.OperatorHandoff.MissingInformation, "exact production object and version")
	require.Contains(t, state.validationReport.OperatorHandoff.MissingInformation, "observation window and service success thresholds")
	require.NotNil(t, state.validationReport.BeforeActionSnapshot)
	require.True(t, state.validationReport.BeforeActionSnapshot.ServiceHealth.Available)
	require.Equal(t, "collector-a", state.validationReport.BeforeActionSnapshot.ServiceHealth.CollectorID)
	require.WithinDuration(t, now, state.validationReport.BeforeActionSnapshot.ServiceHealth.ObservedAt, time.Second)
	require.NotContains(t, state.validationReport.OperatorHandoff.MissingInformation, "fresh pre-action service baseline")
	require.NotNil(t, state.planSteps[0].OperatorHandoff)
	for _, call := range state.toolCalls {
		require.NotEqual(t, ToolRemediation, call.Tool)
	}
}

func TestIncidentConfidenceCapsAgainstTelemetryQuality(t *testing.T) {
	state := &workflowState{
		risk: JointRiskAssessment{
			RiskScore: 0.90,
		},
		cooccurrences: []JointRiskCooccurrence{
			{Signals: []string{"cpu", "io"}},
		},
		retrievedDocs: []RetrievedDocumentEvidence{
			{EvidenceID: "doc-1", Score: 0.82},
		},
		telemetryQuality: PromptTelemetryQuality{
			State:      "stale",
			Confidence: 0.25,
		},
	}

	confidence := incidentConfidence(state, []IncidentGroupedSignal{{}, {}, {}})
	require.InDelta(t, 0.40, confidence, 0.001)
}

func TestUnresolvedGapsIncludeTelemetryBlindSpots(t *testing.T) {
	state := &workflowState{
		limitations: []string{"change intelligence unavailable"},
		telemetryQuality: PromptTelemetryQuality{
			State:           "degraded",
			CoveragePercent: 60,
			Confidence:      0.52,
			MissingSignals:  []string{"telemetry integrity"},
			BlindSpots:      []string{"process attribution is missing"},
		},
	}

	gaps := unresolvedGapsFromState(state)
	require.Contains(t, gaps, "no ranked hypothesis reached the evidence threshold")
	require.Contains(t, gaps, "RAG retrieval did not return corroborating evidence")
	require.Contains(t, gaps, "change intelligence unavailable")
	require.Contains(t, gaps, "process attribution is missing")
	require.Contains(t, gaps, "Missing critical signals: telemetry integrity")
}

func TestPotentialRiskFindingsIncludesStructuredFields(t *testing.T) {
	store := ingest.NewMemoryStore()
	index := logindex.NewIndex(logindex.DefaultConfig())
	seedAgentWorkflowData(t, store, index, "collector-potential-risk")

	cfg := DefaultWorkflowConfig()
	engine := NewWorkflowEngine(cfg, store, index, nil, zap.NewNop())

	err := engine.RefreshPotentialRiskFindings(context.Background(), WorkflowRequest{
		Window: 45 * time.Minute,
		Limit:  4,
	})
	require.NoError(t, err)

	findings := engine.PotentialRiskFindings(10, "collector-potential-risk")
	require.NotEmpty(t, findings)
	require.NotEmpty(t, findings[0].RiskSummary)
	require.NotEmpty(t, findings[0].ContributingSignals)
	require.NotEmpty(t, findings[0].Scope)
	require.NotEmpty(t, findings[0].SuggestedInvestigationSteps)
	require.Contains(t, strings.ToLower(findings[0].SuggestedInvestigationSteps[0]), "current")
}

func TestControlPlaneSummaryIncludesEventizedEvidence(t *testing.T) {
	store := ingest.NewMemoryStore()
	index := logindex.NewIndex(logindex.DefaultConfig())
	seedAgentWorkflowData(t, store, index, "collector-summary")

	cfg := DefaultWorkflowConfig()
	engine := NewWorkflowEngine(cfg, store, index, nil, zap.NewNop())

	_, err := engine.EvaluateJointRisk(context.Background(), WorkflowRequest{
		CollectorID: "collector-summary",
		Window:      45 * time.Minute,
		Trigger:     "api_refresh",
	})
	require.NoError(t, err)

	_, err = engine.BuildRCAWorkflow(context.Background(), WorkflowRequest{
		CollectorID: "collector-summary",
		Window:      45 * time.Minute,
		Trigger:     "incident_alert",
	})
	require.NoError(t, err)

	summary := engine.ControlPlaneSummary()
	require.True(t, summary.Enabled)
	require.GreaterOrEqual(t, summary.JointRiskReports, 1)
	require.GreaterOrEqual(t, summary.RCAReports, 1)
	require.Equal(t, "collector-summary", summary.LatestCollectorID)
	require.NotZero(t, summary.LatestJointRiskAt)
	require.NotZero(t, summary.LatestRCAAt)
	require.NotEmpty(t, summary.LatestIncidentSummary)
	require.True(t, summary.TriggeredTrends >= 0)
	require.True(t, summary.InvestigationEvents >= 0)
	require.True(t, summary.WeakSignalClusters >= 0)
	require.GreaterOrEqual(t, summary.RetrievalDecisions, 1)
	require.GreaterOrEqual(t, summary.RecommendationCount, 1)
	require.NotEmpty(t, summary.TopRecommendation)
}

func TestBuildRCAWorkflowSurfacesTelemetryQuality(t *testing.T) {
	store := ingest.NewMemoryStore()
	index := logindex.NewIndex(logindex.DefaultConfig())
	seedAgentWorkflowData(t, store, index, "collector-telemetry-quality")

	cfg := DefaultWorkflowConfig()
	engine := NewWorkflowEngine(cfg, store, index, nil, zap.NewNop())

	report, err := engine.BuildRCAWorkflow(context.Background(), WorkflowRequest{
		CollectorID: "collector-telemetry-quality",
		Window:      45 * time.Minute,
		Trigger:     "incident_alert",
	})
	require.NoError(t, err)
	require.NotEmpty(t, report.TelemetryQuality.State)
	require.Equal(t, report.TelemetryQuality.State, report.Context.TelemetryQuality.State)
	require.Equal(t, report.TelemetryQuality.Confidence, report.Context.TelemetryQuality.Confidence)
}

func TestWorkflowMetricsTrackReasoningRetrievalAndLatency(t *testing.T) {
	store := ingest.NewMemoryStore()
	index := logindex.NewIndex(logindex.DefaultConfig())
	seedAgentWorkflowData(t, store, index, "collector-metrics")

	engine := NewWorkflowEngine(DefaultWorkflowConfig(), store, index, nil, zap.NewNop())
	engine.SetKnowledgeBase(newWorkflowTestKnowledgeBase(t))

	_, err := engine.EvaluateJointRisk(context.Background(), WorkflowRequest{
		CollectorID: "collector-metrics",
		Window:      45 * time.Minute,
		Trigger:     "metrics-test",
	})
	require.NoError(t, err)

	_, err = engine.BuildRCAWorkflow(context.Background(), WorkflowRequest{
		CollectorID: "collector-metrics",
		Window:      45 * time.Minute,
		Trigger:     "metrics-test",
	})
	require.NoError(t, err)

	stats := engine.Metrics()
	require.Greater(t, stats.ReasoningStepsTotal, uint64(0))
	require.Greater(t, stats.RetrievalHitsTotal, uint64(0))
	require.Greater(t, stats.WorkflowRunsTotal, uint64(0))
	require.Greater(t, stats.IncidentRCARunsTotal, uint64(0))
	require.Greater(t, stats.WorkflowLatencySeconds, 0.0)
	require.Greater(t, stats.IncidentRCALatencySeconds, 0.0)
	require.Greater(t, stats.TokenCostTotal, uint64(0))
	require.Greater(t, stats.AvgConfidence, 0.0)
}

func TestBuildInitialPlanStepsSkipsIrrelevantSecuritySteps(t *testing.T) {
	state := &workflowState{
		workflowType: "rca",
		collectorID:  "collector-plan",
		riskSignals: []JointRiskSignal{
			{
				ID:        "cpu_pressure",
				Name:      "CPU usage",
				Scope:     "node",
				Entity:    "collector-plan",
				Severity:  "high",
				Triggered: true,
			},
		},
		scopeRisks: []ScopeRisk{{Scope: "node", Entity: "collector-plan", Score: 0.73}},
		topoData: topologyToolData{
			Snapshot: TopologySnapshot{
				Nodes: []TopologyNode{{ID: "collector-plan", Name: "collector-plan", Type: "node"}},
			},
		},
	}

	steps := buildInitialPlanSteps(state)
	tools := make([]ToolName, 0, len(steps))
	for _, step := range steps {
		tools = append(tools, step.Tool)
	}

	require.Contains(t, tools, ToolMetrics)
	require.Contains(t, tools, ToolSimilarCase)
	require.Contains(t, tools, ToolRunbookRetrieval)
	require.NotContains(t, tools, ToolSecurity)
	require.NotContains(t, tools, ToolEBPFQuery)
	require.NotContains(t, tools, ToolSecurityGraph)
	require.NotContains(t, tools, ToolProcessLineage)
}

func TestBuildInitialPlanStepsAddsProfilingForDerivedHighPriority(t *testing.T) {
	state := &workflowState{
		workflowType: "rca",
		collectorID:  "collector-high-plan",
		riskSignals: []JointRiskSignal{
			{ID: "cpu_pressure", Name: "CPU usage", Severity: "high", Triggered: true},
			{ID: "io_latency", Name: "IO latency p99", Severity: "high", Triggered: true},
		},
	}

	steps := buildInitialPlanSteps(state)
	foundProfiling := false
	for _, step := range steps {
		if step.Tool == ToolProfiling {
			foundProfiling = true
			require.False(t, step.Required)
			break
		}
	}
	require.True(t, foundProfiling, "high-priority RCA plan should include bounded profiling prep even before joint-risk scoring materializes")
}

func TestRCAAgentLoopReportsVerificationGapsWhenRequiredEvidenceFails(t *testing.T) {
	store := ingest.NewMemoryStore()
	index := logindex.NewIndex(logindex.DefaultConfig())
	collectorID := "collector-rca-gap"
	now := time.Now().UTC()
	store.UpsertCollector(&telemetryv1.CollectorInfo{CollectorId: collectorID, Hostname: "gap-host"}, now)
	store.StoreMetrics(collectorID, []*telemetryv1.Metric{
		{Name: "node_cpu_usage_percent", Value: 93, TimestampUnixNano: now.UnixNano()},
	}, now)

	cfg := DefaultWorkflowConfig()
	cfg.MaxPlanIterations = 1
	engine := NewWorkflowEngine(cfg, store, index, nil, zap.NewNop())

	report, err := engine.BuildRCAWorkflow(context.Background(), WorkflowRequest{
		CollectorID: collectorID,
		Window:      30 * time.Minute,
		Trigger:     "gap-check",
	})
	require.NoError(t, err)
	require.False(t, report.AgentLoop.Completed)
	require.Equal(t, "confidence remained too low", report.AgentLoop.StopReason)
	require.NotEmpty(t, report.AgentLoop.PlanSteps)
	require.Equal(t, ToolMetrics, report.AgentLoop.PlanSteps[0].Tool)
	require.False(t, report.AgentLoop.PlanSteps[0].Verified)
	require.True(t, strings.Contains(strings.ToLower(report.AgentLoop.PlanSteps[0].VerificationNote), "insufficient metric history"))
}

func seedAgentWorkflowData(t *testing.T, store *ingest.MemoryStore, index *logindex.Index, collectorID string) {
	t.Helper()

	base := time.Now().Add(-55 * time.Minute).UTC()
	store.UpsertCollector(&telemetryv1.CollectorInfo{CollectorId: collectorID, Hostname: collectorID + "-host"}, base)

	for i := 0; i < 44; i++ {
		ts := base.Add(time.Duration(i) * time.Minute)
		cpu := 40.0 + float64(i)*1.15
		if cpu > 95 {
			cpu = 95
		}
		memPct := 60.0 + float64(i)*0.65
		ioLatencyMs := 5.0 + float64(i)*1.7
		retrans := 0.001 + float64(i)*0.0004
		if retrans > 0.03 {
			retrans = 0.03
		}
		softnet := float64(i) * 0.75
		ioPressure := 1.2 + float64(i)*0.32
		if ioPressure > 26 {
			ioPressure = 26
		}
		memTotal := float64(16 * 1024 * 1024 * 1024)
		memUsed := memTotal * (memPct / 100)

		store.StoreMetrics(collectorID, []*telemetryv1.Metric{
			{Name: "node_cpu_usage_percent", Value: cpu, TimestampUnixNano: ts.UnixNano()},
			{Name: "node_memory_MemTotal_bytes", Value: memTotal, TimestampUnixNano: ts.UnixNano()},
			{Name: "node_memory_Used_bytes", Value: memUsed, TimestampUnixNano: ts.UnixNano()},
			{Name: "node_disk_request_latency_p99_seconds", Value: ioLatencyMs / 1000.0, TimestampUnixNano: ts.UnixNano()},
			{Name: "node_tcp_retransmit_ratio", Value: retrans, TimestampUnixNano: ts.UnixNano()},
			{Name: "node_softnet_dropped_per_second", Value: softnet, TimestampUnixNano: ts.UnixNano()},
			{Name: "node_pressure_io_full_avg10", Value: ioPressure, TimestampUnixNano: ts.UnixNano()},
			{Name: "rca_net_process_connections", Value: 380 + float64(i), TimestampUnixNano: ts.UnixNano(), Labels: []*telemetryv1.Label{{Key: "pid", Value: "2100"}, {Key: "name", Value: "checkout-api"}}},
			{Name: "rca_memory_process_rss_bytes", Value: 350*1024*1024 + float64(i)*1024*1024, TimestampUnixNano: ts.UnixNano(), Labels: []*telemetryv1.Label{{Key: "pid", Value: "2100"}, {Key: "name", Value: "checkout-api"}, {Key: "pod_uid", Value: "pod-checkout-a"}, {Key: "job", Value: "checkout"}}},
		}, ts)

		if i%4 == 0 {
			store.StoreLogs(collectorID, []*telemetryv1.LogFingerprint{
				{Fingerprint: "timeout", Count: 2 + uint64(i/4), Example: "error timeout contacting payment service after deploy"},
				{Fingerprint: "permissions", Count: 1, Example: "warning weak permission chmod 777 in cache directory"},
			}, ts)
		}

		if index != nil {
			level := "info"
			message := "healthy request"
			count := uint64(1)
			if i%3 == 0 {
				level = "error"
				count = 2
				message = "timeout contacting payment dependency after rollout checkout-v2"
			}
			if i%6 == 0 {
				level = "warn"
				message = "weak permission warning world-writable cache directory"
			}
			index.AddBatch([]logindex.RawEvent{{
				Timestamp:   ts,
				CollectorID: collectorID,
				Hostname:    collectorID + "-host",
				Service:     "checkout",
				Process:     "checkout-api",
				PID:         "2100",
				Level:       level,
				Source:      "app",
				Message:     message,
				Count:       count,
			}})
		}
	}
}
