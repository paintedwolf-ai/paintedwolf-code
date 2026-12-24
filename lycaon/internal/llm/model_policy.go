package llm

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/settingsfile"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
)

// PoolSelection is how single-agent dispatch picks from the pool.
type PoolSelection string

const (
	PoolSelectionRoundRobin PoolSelection = "round_robin"
	PoolSelectionRandom     PoolSelection = "random"
	PoolSelectionFirst      PoolSelection = "first"
)

// ModelRef is a provider + model pair.
type ModelRef struct {
	ProviderID string `yaml:"provider_id" json:"provider_id"`
	Model      string `yaml:"model" json:"model"`
}

// AgentPool is the shared subagent model pool.
type AgentPool struct {
	Selection PoolSelection `yaml:"selection" json:"selection"`
	Models    []ModelRef    `yaml:"models" json:"models"`
}

// ModelPolicy holds coordinator, lite, and agent pool settings.
type ModelPolicy struct {
	ThinkingOverrides []modelcall.ThinkingOverride `yaml:"thinking_overrides,omitempty" json:"thinking_overrides,omitempty"`
	Coordinator       ModelRef                     `yaml:"coordinator" json:"coordinator"`
	Lite              ModelRef                     `yaml:"lite" json:"lite"`
	AgentPool         AgentPool                    `yaml:"agent_pool" json:"agent_pool"`
}

// PolicyStore merges bundled, global, and project policies.
type PolicyStore struct {
	file    settingsfile.File[ModelPolicy]
	bundled ModelPolicy
}

// NewPolicyStoreAt opens the global policy at an explicit path.
func NewPolicyStoreAt(globalPath string) (*PolicyStore, error) {
	s := &PolicyStore{file: settingsfile.File[ModelPolicy]{Path: globalPath, Decode: decodePolicy}}
	if err := s.reloadBundled(); err != nil {
		return nil, err
	}
	if err := s.file.Check(); err != nil {
		return nil, err
	}
	return s, nil
}

// NewPolicyStore loads bundled policy and the optional global overlay.
func NewPolicyStore() (*PolicyStore, error) {
	globalPath, err := userModelPolicyPath()
	if err != nil {
		return nil, err
	}
	return NewPolicyStoreAt(globalPath)
}

// decodePolicy parses one policy layer.
func decodePolicy(data []byte) (ModelPolicy, error) {
	p, err := settingsfile.Strict[ModelPolicy](data)
	if err != nil {
		return ModelPolicy{}, fmt.Errorf("parse model policy: %w", err)
	}
	if err := validatePolicyShape(p); err != nil {
		return ModelPolicy{}, fmt.Errorf("validate model policy: %w", err)
	}
	return p, nil
}

func validatePolicyShape(p ModelPolicy) error {
	if err := validateThinkingOverrides(p.ThinkingOverrides); err != nil {
		return err
	}
	switch p.AgentPool.Selection {
	case "", PoolSelectionRoundRobin, PoolSelectionRandom, PoolSelectionFirst:
	default:
		return fmt.Errorf("unknown agent_pool.selection %q", p.AgentPool.Selection)
	}
	refs := append([]ModelRef{p.Coordinator, p.Lite}, p.AgentPool.Models...)
	for _, ref := range refs {
		if (ref.ProviderID == "") != (ref.Model == "") {
			return fmt.Errorf("provider_id and model must be set together")
		}
	}
	return nil
}

func (s *PolicyStore) reloadBundled() error {
	data, err := config.Read(config.ModelPolicy)
	if err != nil {
		return err
	}
	p, err := decodePolicy(data)
	if err != nil {
		return err
	}
	s.bundled = normalizePolicy(p)
	return nil
}

func cloneModelPolicy(p ModelPolicy) ModelPolicy {
	p.ThinkingOverrides = cloneThinkingOverrides(p.ThinkingOverrides)
	p.AgentPool.Models = slices.Clone(p.AgentPool.Models)
	return p
}

func normalizePolicy(p ModelPolicy) ModelPolicy {
	p = cloneModelPolicy(p)
	if p.AgentPool.Selection == "" {
		p.AgentPool.Selection = PoolSelectionRoundRobin
	}
	return p
}

func modelRefSet(r ModelRef) bool {
	return r.ProviderID != "" || r.Model != ""
}

func mergeModelRef(base, overlay ModelRef) ModelRef {
	if !modelRefSet(overlay) {
		return base
	}
	return overlay
}

// policyHasContent distinguishes an inherited overlay.
func policyHasContent(p ModelPolicy) bool {
	if len(p.ThinkingOverrides) > 0 {
		return true
	}
	if modelRefSet(p.Coordinator) || modelRefSet(p.Lite) {
		return true
	}
	for _, m := range p.AgentPool.Models {
		if modelRefSet(m) {
			return true
		}
	}
	return false
}

// mergePolicy keeps base values for empty overlay slots.
func mergePolicy(base, overlay ModelPolicy) ModelPolicy {
	out := base
	out.ThinkingOverrides = mergeThinkingOverrides(base.ThinkingOverrides, overlay.ThinkingOverrides)
	out.Coordinator = mergeModelRef(base.Coordinator, overlay.Coordinator)
	out.Lite = mergeModelRef(base.Lite, overlay.Lite)
	if overlay.AgentPool.Selection != "" {
		out.AgentPool.Selection = overlay.AgentPool.Selection
	}
	if len(overlay.AgentPool.Models) > 0 {
		out.AgentPool.Models = append([]ModelRef(nil), overlay.AgentPool.Models...)
	}
	return normalizePolicy(out)
}

// Unassigned coordinator roles follow the admitted local model.
func CoordinatorRefWithLocalDefault(p ModelPolicy, model string) ModelRef {
	if modelRefSet(p.Coordinator) {
		return selectedLocalRef(p.Coordinator, model)
	}
	if model != "" {
		return ModelRef{ProviderID: IncludedProviderID, Model: model}
	}
	return p.Coordinator
}

// SummarizerRef returns the lite override when set, otherwise the coordinator default.
func SummarizerRef(p ModelPolicy) ModelRef {
	if ref := p.Lite; ref.ProviderID != "" && ref.Model != "" {
		return ref
	}
	return p.Coordinator
}

// An unassigned summarizer uses the admitted local model before the coordinator.
func SummarizerRefWithLocalDefault(p ModelPolicy, model string) ModelRef {
	if ref := p.Lite; ref.ProviderID != "" && ref.Model != "" {
		return selectedLocalRef(ref, model)
	}
	if model != "" {
		return ModelRef{ProviderID: IncludedProviderID, Model: model}
	}
	return SummarizerRef(p)
}

// SummarizerSharesCoordinator detects shared provider capacity.
func SummarizerSharesCoordinator(p ModelPolicy) bool {
	sum := SummarizerRef(p)
	coord := p.Coordinator
	if sum.ProviderID == "" || coord.ProviderID == "" {
		return true
	}
	return sum.ProviderID == coord.ProviderID
}

// SummarizerSharesCoordinatorWithLocalDefault detects shared provider capacity after local-default resolution.
func SummarizerSharesCoordinatorWithLocalDefault(p ModelPolicy, model string) bool {
	sum := SummarizerRefWithLocalDefault(p, model)
	coord := CoordinatorRefWithLocalDefault(p, model)
	if sum.ProviderID == "" || coord.ProviderID == "" {
		return true
	}
	return sum.ProviderID == coord.ProviderID
}

func policyProjectKey(projectDir string) string {
	clean := filepath.Clean(projectDir)
	if abs, err := filepath.Abs(clean); err == nil {
		clean = abs
	}
	// The key identifies a project, so two names for one directory must not
	// produce two policies.
	if canonical := fspath.CanonicalPath(clean); canonical != "" {
		clean = canonical
	}
	return clean
}

// Get returns the merged policy for a scope.
func (s *PolicyStore) Get(scope SettingsScope, projectDir string) (ModelPolicy, error) {
	if scope == SettingsScopeProject && projectDir != "" {
		return s.GetForProjectRoots([]string{projectDir})
	}
	return s.GetForProjectRoots(nil)
}

// GetForProjectRoots merges project policies in primary-then-active order.
func (s *PolicyStore) GetForProjectRoots(projectDirs []string) (ModelPolicy, error) {
	if err := settingsoverlay.CheckFormats(projectDirs); err != nil {
		return ModelPolicy{}, err
	}
	global, err := s.file.Read()
	if err != nil {
		return ModelPolicy{}, err
	}
	p := mergePolicy(cloneModelPolicy(s.bundled), global.Value)
	seen := make(map[string]struct{}, len(projectDirs))
	for _, projectDir := range projectDirs {
		projectDir = strings.TrimSpace(projectDir)
		if projectDir == "" {
			continue
		}
		key := policyProjectKey(projectDir)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		project, err := projectPolicy(key).Read()
		if err != nil {
			return ModelPolicy{}, err
		}
		p = mergePolicy(p, project.Value)
	}
	return p, nil
}

// Overlay returns one stored layer without parent merging.
func (s *PolicyStore) Overlay(scope SettingsScope, projectDir string) (ModelPolicy, error) {
	file, err := s.layer(scope, projectDir)
	if err != nil {
		return ModelPolicy{}, err
	}
	present, err := file.Read()
	return present.Value, err
}

func (s *PolicyStore) layer(scope SettingsScope, projectDir string) (settingsfile.File[ModelPolicy], error) {
	if scope != SettingsScopeProject || projectDir == "" {
		return s.file, nil
	}
	return projectPolicy(policyProjectKey(projectDir)), settingsoverlay.CheckFormats([]string{projectDir})
}

func projectPolicy(projectKey string) settingsfile.File[ModelPolicy] {
	return settingsfile.File[ModelPolicy]{Path: settingsoverlay.ProjectOverlayPath(projectKey, settingsoverlay.BasenameModelPolicy), Decode: decodePolicy}
}

// Update changes one stored layer. A project layer that assigns nothing is
// removed, so the project inherits.
func (s *PolicyStore) Update(scope SettingsScope, projectDir string, change func(*ModelPolicy) error) error {
	file, err := s.layer(scope, projectDir)
	if err != nil {
		return err
	}
	_, err = file.Update(func(present settingsfile.Content[ModelPolicy]) (*ModelPolicy, error) {
		next := cloneModelPolicy(present.Value)
		if err := change(&next); err != nil {
			return nil, err
		}
		if err := validatePolicyShape(next); err != nil {
			return nil, err
		}
		if scope == SettingsScopeProject && !policyHasContent(next) {
			return nil, nil
		}
		return &next, nil
	})
	return err
}

// ListsVersion names the lists of a layer that a save replaces whole.
func (p ModelPolicy) ListsVersion() (settingsfile.Version, error) {
	return settingsfile.VersionOf([]any{p.AgentPool, p.ThinkingOverrides})
}

// ModelPolicyPatch: nil fields are not written.
type ModelPolicyPatch struct {
	ThinkingOverrides *[]modelcall.ThinkingOverride
	Coordinator       *ModelRef
	Lite              *ModelRef
	AgentPool         *AgentPool
	// Lists names the lists an AgentPool or ThinkingOverrides replaces.
	Lists settingsfile.Version
}

func (p ModelPolicyPatch) empty() bool {
	return p.Coordinator == nil && p.Lite == nil && p.AgentPool == nil && p.ThinkingOverrides == nil
}

func applyPolicyPatch(base ModelPolicy, patch ModelPolicyPatch) ModelPolicy {
	out := base
	if patch.ThinkingOverrides != nil {
		out.ThinkingOverrides = cloneThinkingOverrides(*patch.ThinkingOverrides)
	}
	if patch.Coordinator != nil {
		out.Coordinator = *patch.Coordinator
	}
	if patch.Lite != nil {
		out.Lite = *patch.Lite
	}
	if patch.AgentPool != nil {
		out.AgentPool = *patch.AgentPool
	}
	return cloneModelPolicy(out)
}

// SettingsScope identifies global vs project settings.
type SettingsScope string

const (
	SettingsScopeGlobal  SettingsScope = "global"
	SettingsScopeProject SettingsScope = "project"
)

func selectedLocalRef(ref ModelRef, model string) ModelRef {
	if model != "" && isBundledLocalModel(ref.ProviderID, ref.Model) {
		ref.Model = model
	}
	return ref
}
