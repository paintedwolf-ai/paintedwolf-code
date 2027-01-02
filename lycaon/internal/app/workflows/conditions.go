package workflows

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/policycode/registered"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/scan"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowblueprintfiles "github.com/lycaon/lycaon/internal/workflow/blueprintfiles"
	workflowcomposition "github.com/lycaon/lycaon/internal/workflow/composition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	workflowvalidation "github.com/lycaon/lycaon/internal/workflow/validation"
	"github.com/lycaon/lycaon/internal/workflowdiag"
	"github.com/lycaon/lycaon/pkg/api"
)

// ConditionDependencies declares dependencies needed to construct condition and rule engines.
type ConditionDependencies struct {
	ModuleRoot              string
	PlanCloseout            func(ctx context.Context, sessionID string) (bool, error)
	PlanWorkIDs             func(ctx context.Context, sessionID string) ([]string, error)
	ScanReads               *scan.ReadStore
	ScanObligation          *scan.WorkflowObligation
	Snapshots               *sourcesnapshot.Store
	GatesCfg                scancfg.GatesConfig
	SecurityScannersEnabled func() bool
	Checkpoints             hitl.CheckpointManager
	WorkerTasks             *worker.TaskReads
	WorkerFacts             workeroutcomes.WorkerFactsPort
	WorkerState             *workeroutcomes.State
	Agents                  *orchestration.MemoryAgentRegistry
	Postures                *profiles.PostureRegistry
	EffectiveCatalog        *extpacks.EffectiveCatalog
	ProjectSettingsGate     *settings.ProjectSurfaceGate
	SourceVerifyPassed      func(ctx context.Context, sessionID string) (bool, error)
	DeliveryReported        func(ctx context.Context, sessionID, runID, phase string) (bool, error)
	PolicyCodes             registered.SessionCodes
}

// BuildConditions initializes condition evaluation, rules engine, and composition services.
func (r *Runtime) BuildConditions(ctx context.Context, deps ConditionDependencies) error {
	proactiveCategories := deps.GatesCfg.Gates.ProactiveCategories
	if len(proactiveCategories) == 0 {
		proactiveCategories = scancfg.DefaultGatesConfig().Gates.ProactiveCategories
	}

	condReg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{
		SessionWorkIDs: deps.PlanWorkIDs,
		Evidence:       conditions.StoreEvidenceReader{Store: r.Evidence},
		ObligationResolvers: map[string]conditions.ObligationStatusReader{
			scan.WorkflowObligationKind: deps.ScanObligation,
		},
		BlueprintContent: func(_ context.Context, projectDir, relPath string) (string, error) {
			return workflowblueprintfiles.ReadBlueprintFile(projectDir, relPath)
		},
		StripTitle:              guidance.StripHostBlocks,
		PlanCloseout:            deps.PlanCloseout,
		SourceVerifyPassed:      deps.SourceVerifyPassed,
		DeliveryReported:        deps.DeliveryReported,
		ScanLedger:              deps.ScanReads,
		SourceSnapshots:         deps.Snapshots,
		ScanProactiveCategories: proactiveCategories,
		SecurityScannersEnabled: deps.SecurityScannersEnabled,
		ApprovalDenied:          deps.Checkpoints.SessionApprovalDenied,
		WorkerCycleIdle: func(projectID, sessionID, completingJobID string) (bool, error) {
			if deps.WorkerState != nil {
				return deps.WorkerState.WorkerCycleIdleByID(ctx, projectID, sessionID, completingJobID)
			}
			var ledger workeroutcomes.CycleLedger
			var bounded workeroutcomes.BoundedParentLedger
			if deps.WorkerTasks != nil {
				ledger = deps.WorkerTasks
				bounded = deps.WorkerTasks.ParentReads
			}
			reading, err := workeroutcomes.ReadParent(ctx, workeroutcomes.ReadParentRequest{
				ProjectID:            projectID,
				CoordinatorSessionID: sessionID,
				WorkerEnabled:        deps.WorkerTasks != nil,
				Ledger:               ledger,
				BoundedLedger:        bounded,
				Facts:                deps.WorkerFacts,
			})
			if err != nil {
				return false, err
			}
			ws := reading.WholeSetWait(completingJobID)
			if !ws.Known {
				return false, ws.Unknown
			}
			return ws.Satisfied, nil
		},
		ChildRunStatus: func(ctx context.Context, childRunID string) (string, error) {
			child, err := r.Store.Runs.Get(ctx, childRunID)
			if errors.Is(err, runstate.ErrNotFound) {
				return "", nil
			}
			if err != nil {
				return "", err
			}
			if child == nil {
				return "", nil
			}
			return string(child.Status), nil
		},
	})
	if err != nil {
		return fmt.Errorf("condition registry: %w", err)
	}
	r.Conditions = condReg
	if err := rules.RegisterRuleConditions(r.Conditions); err != nil {
		return fmt.Errorf("rule conditions: %w", err)
	}

	bundledRules, err := rules.LoadBundledRules()
	if err != nil {
		return fmt.Errorf("rules config: %w", err)
	}
	r.BundledRules = bundledRules

	if err := rules.ValidatePostureRules(deps.Postures, api.AllSessionPostureValues(), r.BundledRules); err != nil {
		return fmt.Errorf("posture rules: %w", err)
	}

	ruleConfigs := make([]*rules.RulesConfig, 0, len(r.BundledRules))
	for _, cfg := range r.BundledRules {
		ruleConfigs = append(ruleConfigs, cfg)
	}
	if diags := workflowvalidation.ValidateBundled(r.Conditions, r.Manifests, ruleConfigs); len(diags) > 0 {
		return fmt.Errorf("vocabulary validation: %s", workflowdiag.Summarize(diags))
	}
	r.Manager.SetConditionRegistry(r.Conditions)

	obligationSpecs := workflow.ObligationSpecsFromKinds(r.Manager.Obligations.Kinds)
	composer := &workflowcomposition.Composer{
		ModuleRoot:   deps.ModuleRoot,
		SessionStore: r.Drafts,
		Registry:     r.Conditions,
		Obligations:  obligationSpecs,
		Agents:       deps.Agents,
	}
	if composePolicy, err := workflowcomposition.LoadComposePolicy(); err != nil {
		return fmt.Errorf("compose policy: %w", err)
	} else {
		composer.Policy = composePolicy
	}

	templates, err := workflowcomposition.LoadTemplatesEffective(deps.EffectiveCatalog)
	if err != nil {
		return fmt.Errorf("workflow templates: %w", err)
	}
	composer.Templates = templates
	r.Composer = composer

	r.Persister = &workflowcomposition.Persister{
		ModuleRoot:   deps.ModuleRoot,
		SessionStore: r.Drafts,
		Registry:     r.Conditions,
		Obligations:  obligationSpecs,
		Agents:       deps.Agents,
		Policy:       composer.Policy,
	}

	ruleEngine, err := rules.NewPostureRuleEngine(deps.Postures, r.BundledRules, r.Conditions)
	if err != nil {
		return fmt.Errorf("posture rule engine: %w", err)
	}
	r.Rules = ruleEngine
	r.ProjectRules = rules.NewProjectRulesOverlay(r.Conditions, deps.PolicyCodes)
	r.Rules.Overlay = r.ProjectRules
	if deps.ProjectSettingsGate != nil {
		r.Rules.ProjectSettingsApply = deps.ProjectSettingsGate.Applies
	}
	return nil
}
