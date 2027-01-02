package workflowvalidate

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/toolsurface"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowvalidation "github.com/lycaon/lycaon/internal/workflow/validation"
	"github.com/lycaon/lycaon/internal/workflowdiag"
	"github.com/lycaon/lycaon/pkg/api"
)

// CatalogValidateMode selects which catalog slice to validate.
type CatalogValidateMode int

const (
	ModeBundled CatalogValidateMode = iota // shipped catalog + surfaces + templates + spawn SSOT
	ModeProject                            // {project}/<overlay>/workflows (third-party surface)
	ModePaths                              // explicit author yaml paths (same overlay rules as Project)
)

// CatalogValidateOptions configures ValidateCatalog.
type CatalogValidateOptions struct {
	ConfigRoot string   // lycaon module root (…/lycaon)
	ProjectDir string   // optional; loads {project}/<overlay>/workflows
	Paths      []string // optional explicit yaml paths (author files)
	Mode       CatalogValidateMode

	// surfacePlans replaces the bundled surface catalog in tests. Nil reads the shipped one.
	surfacePlans func(rootCount int) (map[string]toolsurface.Plan, error)
}

// ValidateCatalog runs the full host-runnable catalog gate.
// Returns diagnostics for content problems; error only on resolve/IO failure
// that prevents running checks (e.g. missing config root).
func ValidateCatalog(ctx context.Context, opts CatalogValidateOptions) ([]api.ComposeValidationError, error) {
	if strings.TrimSpace(opts.ConfigRoot) == "" {
		opts.ConfigRoot = configlayout.FindModuleRootFrom(".")
	}
	if _, err := workflowdiag.Load(); err != nil {
		return nil, fmt.Errorf("workflow diagnostics catalog: %w", err)
	}

	condReg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	if err != nil {
		return nil, fmt.Errorf("condition registry: %w", err)
	}
	if err := rules.RegisterRuleConditions(condReg); err != nil {
		return nil, fmt.Errorf("rule conditions: %w", err)
	}

	var out []api.ComposeValidationError

	if opts.Mode == ModePaths {
		if len(opts.Paths) == 0 {
			return nil, fmt.Errorf("ModePaths requires Paths")
		}
		// The project's own workflows only serve what the named files extend, so
		// a broken one among them does not stop the check of the named files.
		rawCatalog, _, projectErr := workflowdef.LoadRawCatalogWithSources(opts.ProjectDir)
		var err error
		if projectErr != nil {
			rawCatalog, _, err = workflowdef.LoadRawCatalogWithSources("")
		}
		if err != nil {
			return []api.ComposeValidationError{workflowdiag.EmitDefault(workflowdiag.MustCode("load_error"), "catalog", //nolint:nilerr // the load error is returned as a api.ComposeValidationError, which is this API's error channel
				map[string]any{"detail": err.Error()})}, nil
		}
		agents, err := loadAgents(ctx)
		if err != nil {
			return []api.ComposeValidationError{workflowdiag.EmitDefault(workflowdiag.MustCode("load_error"), "agents", //nolint:nilerr // the load error is returned as a api.ComposeValidationError, which is this API's error channel
				map[string]any{"detail": err.Error()})}, nil
		}
		type loadedPath struct {
			path     string
			manifest workflowdef.Manifest
		}
		loaded := make([]loadedPath, 0, len(opts.Paths))
		for _, p := range opts.Paths {
			m, err := workflowdef.LoadManifestFromFile(p)
			if err != nil {
				if issues := workflowvalidation.PredicateLoadErrors(err, p); len(issues) > 0 {
					out = append(out, issues...)
					continue
				}
				out = append(out, workflowdiag.InFile(p, workflowdiag.EmitDefault(workflowdiag.MustCode("load_error"), "",
					map[string]any{"detail": err.Error()})))
				continue
			}
			rawCatalog[m.ID+"@"+m.Version] = m
			loaded = append(loaded, loadedPath{path: p, manifest: m})
		}
		for _, item := range loaded {
			eff, err := workflowdef.ResolveManifestChainUnpruned(item.manifest, rawCatalog)
			if err != nil {
				if projectErr != nil {
					out = append(out, workflowdiag.InFile(item.path, workflowdiag.EmitDefault(workflowdiag.MustCode("load_error"), "extends",
						map[string]any{"detail": projectErr.Error()})))
					continue
				}
				out = append(out, extendsDiags(item.path, err)...)
				continue
			}
			out = append(out, validateOne(opts, condReg, agents, item.path, eff, true)...)
		}
		return out, nil
	}

	reg, sources, err := CatalogSources(opts)
	if err != nil {
		if issues := workflowvalidation.PredicateLoadErrors(err, ""); len(issues) > 0 {
			return issues, nil
		}
		return []api.ComposeValidationError{workflowdiag.EmitDefault(workflowdiag.MustCode("load_error"), "catalog",
			map[string]any{"detail": err.Error()})}, nil
	}
	if err := assertSourceBijection(reg, sources); err != nil {
		return []api.ComposeValidationError{workflowdiag.EmitDefault(workflowdiag.MustCode("load_error"), "catalog", //nolint:nilerr // the bijection error is returned as a api.ComposeValidationError, which is this API's error channel
			map[string]any{"detail": err.Error()})}, nil
	}

	var projectDir string
	if opts.Mode == ModeProject {
		projectDir = opts.ProjectDir
		if projectDir == "" {
			projectDir = "."
		}
	}
	rawCatalog, _, rawErr := workflowdef.LoadRawCatalogWithSources(projectDir)
	if rawErr != nil {
		return []api.ComposeValidationError{workflowdiag.EmitDefault(workflowdiag.MustCode("load_error"), "catalog", //nolint:nilerr // the load error is returned as a api.ComposeValidationError, which is this API's error channel
			map[string]any{"detail": rawErr.Error()})}, nil
	}

	ruleConfigs, err := rules.LoadBundledRuleConfigs()
	if err != nil {
		return []api.ComposeValidationError{workflowdiag.EmitDefault(workflowdiag.MustCode("load_error"), "rules", //nolint:nilerr // the load error is returned as a api.ComposeValidationError, which is this API's error channel
			map[string]any{"detail": err.Error()})}, nil
	}
	out = append(out, workflowvalidation.ValidateBundled(condReg, reg, ruleConfigs)...)

	agents, err := loadAgents(ctx)
	if err != nil {
		out = append(out, workflowdiag.EmitDefault(workflowdiag.MustCode("load_error"), "agents",
			map[string]any{"detail": err.Error()}))
	}

	srcByKey := map[string]WorkflowSource{}
	for _, s := range sources {
		srcByKey[s.Key] = s
	}
	// Overlay rules apply to author-written manifests only; the shipped base
	// legitimately uses bundled-only leaves and shipped surface profiles.
	for key, m := range reg.All() {
		src := srcByKey[key]
		path := src.Path
		if path == "" {
			path = key
		}
		if src.Origin == workflowdef.OriginArchive {
			// Released bytes are not held to rules written after they shipped.
			out = append(out, checkArchivedGuidance(path, m)...)
			continue
		}
		target := m
		if rawM, ok := rawCatalog[key]; ok {
			if unpruned, err := workflowdef.ResolveManifestChainUnpruned(rawM, rawCatalog); err == nil {
				target = unpruned
			}
		}
		out = append(out, validateOne(opts, condReg, agents, path, target, src.Origin == workflowdef.OriginOverlay)...)
	}

	if opts.Mode == ModeBundled {
		// Surface progress checks the bundled surface catalog, so report it only when validating the bundled catalog.
		out = append(out, checkSurfaceProgress(opts)...)
		out = append(out, validateBundledExtras(opts, condReg, reg)...)
	}
	return out, nil
}

func validateOne(
	opts CatalogValidateOptions,
	condReg *conditions.ConditionRegistry,
	agents orchestration.AgentRegistry,
	path string,
	m workflowdef.Manifest,
	overlayRules bool,
) []api.ComposeValidationError {
	var out []api.ComposeValidationError
	for _, d := range validateManifestContract(m) {
		out = append(out, workflowdiag.InFile(path, d))
	}
	for _, d := range workflowvalidation.ValidateComposeManifest(condReg, shippedObligationSpecs(), m) {
		out = append(out, workflowdiag.InFile(path, d))
	}
	for _, d := range workflowvalidation.ValidatePhaseReachability(m) {
		out = append(out, workflowdiag.InFile(path, d))
	}
	moduleRoot := opts.ConfigRoot
	for _, d := range workflowvalidation.ValidateAllowedAgents(agents, m.AllowedAgents) {
		out = append(out, workflowdiag.InFile(path, d))
	}
	projectDir := opts.ProjectDir
	for _, d := range workflowvalidation.ValidateRulesPaths(moduleRoot, projectDir, m.Rules) {
		out = append(out, workflowdiag.InFile(path, d))
	}
	checks := append(checkLeaveability(m), checkClosure(opts, path, m, overlayRules)...)
	if overlayRules {
		if m.WorkflowFormat == 0 {
			checks = append(checks, checkOverlayGateKit(m)...)
		}
		checks = append(checks, checkOverlayExplicitSurfaces(m)...)
		checks = append(checks, checkOverlayAttachSessionCreate(m)...)
	}
	for _, d := range checks {
		out = append(out, workflowdiag.InFile(path, d))
	}
	return out
}

// validateManifestContract enforces manifest-level load contracts shared with
// ResolveAllManifests without duplicating dangling-target errors already
// emitted by ValidatePhaseReachability.
func validateManifestContract(m workflowdef.Manifest) []api.ComposeValidationError {
	var out []api.ComposeValidationError
	if m.Request == nil {
		out = append(out, workflowdiag.EmitDefault(workflowdiag.MustCode("load_error"), "request",
			map[string]any{"detail": fmt.Sprintf("workflow manifest %s: request required", m.ID)}))
	}
	for _, phase := range m.PhaseDefs {
		if phase.ReviewLoop != nil && phase.ReviewLoop.ReconcilesPhase != "" {
			target, ok := m.PhaseByID(phase.ReviewLoop.ReconcilesPhase)
			if !ok || target.ID == phase.ID || target.ReviewLoop == nil {
				out = append(out, workflowdiag.EmitDefault(workflowdiag.MustCode("load_error"),
					fmt.Sprintf("phases[%s].review_loop.reconciles_phase", phase.ID),
					map[string]any{"detail": fmt.Sprintf("phase %q: reconciles_phase must reference a different review phase", phase.ID)}))
			} else if len(phase.ReviewLoop.CoverageReviewers) > 0 && !target.ReviewLoop.CarriesCoverage() {
				out = append(out, workflowdiag.EmitDefault(workflowdiag.MustCode("load_error"),
					fmt.Sprintf("phases[%s].review_loop.reconciles_phase", phase.ID),
					map[string]any{"detail": fmt.Sprintf("phase %q: coverage reviewers require a reconciled coverage verdict", phase.ID)}))
			}
		}
		for _, link := range []struct{ field, target string }{
			{field: "next", target: strings.TrimSpace(phase.Next)},
			{field: "child_next", target: strings.TrimSpace(phase.ChildNext)},
		} {
			if link.target == "" {
				continue
			}
			if phase.Terminal {
				out = append(out, workflowdiag.EmitDefault(workflowdiag.MustCode("load_error"),
					fmt.Sprintf("phases[%s].%s", phase.ID, link.field),
					map[string]any{"detail": fmt.Sprintf("workflow manifest %s: terminal phase %q cannot declare %s", m.ID, phase.ID, link.field)}))
			}
			if link.field == "child_next" && link.target == phase.ID {
				out = append(out, workflowdiag.EmitDefault(workflowdiag.MustCode("load_error"),
					fmt.Sprintf("phases[%s].child_next", phase.ID),
					map[string]any{"detail": fmt.Sprintf("workflow manifest %s: phase %q child_next must leave the phase", m.ID, phase.ID)}))
			}
		}
	}
	return out
}

func extendsDiags(path string, err error) []api.ComposeValidationError {
	return []api.ComposeValidationError{workflowdiag.InFile(path, workflowdiag.EmitDefault(workflowdiag.MustCode("extends_error"), "",
		map[string]any{"detail": err.Error(), "extends": ""}))}
}

func assertSourceBijection(reg *workflowdef.Registry, sources []WorkflowSource) error {
	regKeys := map[string]struct{}{}
	for k := range reg.All() {
		regKeys[k] = struct{}{}
	}
	srcKeys := map[string]struct{}{}
	for _, s := range sources {
		if _, dup := srcKeys[s.Key]; dup {
			return fmt.Errorf("duplicate source key %s", s.Key)
		}
		srcKeys[s.Key] = struct{}{}
		if _, ok := regKeys[s.Key]; !ok {
			return fmt.Errorf("source %s missing from registry", s.Key)
		}
	}
	for k := range regKeys {
		if _, ok := srcKeys[k]; !ok {
			return fmt.Errorf("registry key %s missing source", k)
		}
	}
	return nil
}

func loadAgents(ctx context.Context) (orchestration.AgentRegistry, error) {
	reg := orchestration.NewMemoryAgentRegistry()
	if err := orchestration.LoadRequiredAgentRegistry(ctx, reg); err != nil {
		return nil, err
	}
	return reg, nil
}
