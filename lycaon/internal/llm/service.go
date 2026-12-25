package llm

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/llm/cacherefresh"
	providercredentials "github.com/lycaon/lycaon/internal/llm/credentials"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/pkg/api"
)

// Service bundles provider settings dependencies for HTTP handlers and main.
type Service struct {
	mutationMu             sync.Mutex
	modelFeedRefreshCancel context.CancelFunc
	modelFeedRefreshDone   <-chan struct{}
	Catalog                *ProviderCatalog
	Credentials            *providercredentials.Store
	Registry               *Registry
	Policy                 *PolicyStore
	Router                 *StaticModelRouter
	Mock                   modelcall.LLMClient
	// Utility shares slot health, single-flight, and service budgets.
	Utility *UtilityPlane
	// CacheRefresh coordinates bounded proactive prompt-cache refresh during eligible host waits.
	CacheRefresh          *cacherefresh.Manager
	cacheRefreshMu        sync.Mutex
	cacheRefreshSlots     *spareSlotTracker
	cacheRefreshDone      <-chan struct{}
	cacheRefreshRates     func(providerID, model string) cacherefresh.RateSpec
	cacheRefreshScope     func(sessionID, agentID string) cacherefresh.ScopeFingerprint
	cacheRefreshStanding  map[string]standingSplitRecord
	cacheRefreshRoutes    map[string]foregroundRouteRecord
	cacheRefreshPolicyRev atomic.Uint64
	// Capacity is the coordinator/worker overload plane.
	Capacity *CapacityGate
	// Refusals records pairs a host declined to serve.
	Refusals *providerretry.ModelRefusalGate
	// Lifecycle publishes occupied utility calls onto the session llm topic.
	Lifecycle          CallLifecycle
	Preparation        ConversationPreparation
	utilityCallsPolicy UtilityCallsPolicy
}

// UtilityCallsEnabled reports whether background utility calls may dispatch to
// configured providers on this host.
func (s *Service) UtilityCallsEnabled() bool {
	if s == nil {
		return UtilityCallsDefault.Enabled()
	}
	return s.utilityCallsPolicy.Enabled()
}

type PolicyValidationError struct{ Err error }

func (e *PolicyValidationError) Error() string { return e.Err.Error() }
func (e *PolicyValidationError) Unwrap() error { return e.Err }

// ApplyModelPolicy validates and persists a partial policy assignment.
func (s *Service) ApplyModelPolicy(ctx context.Context, scope SettingsScope, projectDir string, patch ModelPolicyPatch) error {
	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	if patch.empty() {
		return &PolicyValidationError{Err: errors.New("model policy patch is empty")}
	}
	if err := validatePolicyShape(applyPolicyPatch(ModelPolicy{}, patch)); err != nil {
		return &PolicyValidationError{Err: err}
	}
	if s.Policy == nil {
		return errors.New("model policy store is not configured")
	}
	overlay, err := s.Policy.Overlay(scope, projectDir)
	if err != nil {
		return err
	}
	if scope == SettingsScopeGlobal {
		patch = initialCoordinatorPatch(overlay, patch)
	}
	previous := overlay
	overlay = applyPolicyPatch(overlay, patch)
	// Clearing project workers restores the entire device pool, including selection.
	if scope == SettingsScopeProject && patch.AgentPool != nil && len(patch.AgentPool.Models) == 0 {
		overlay.AgentPool = AgentPool{}
	}
	if err := validatePolicyShape(overlay); err != nil {
		return &PolicyValidationError{Err: err}
	}
	if patch.Coordinator != nil || patch.Lite != nil || patch.AgentPool != nil {
		if err := s.validateNewAssignments(ctx, previous, overlay); err != nil {
			return &PolicyValidationError{Err: err}
		}
	}
	if patch.ThinkingOverrides != nil {
		if err := s.validateThinkingPolicy(ctx, *patch.ThinkingOverrides, previous.ThinkingOverrides); err != nil {
			return &PolicyValidationError{Err: err}
		}
	}
	if scope == SettingsScopeProject {
		if err := s.Policy.PutProject(projectDir, overlay); err != nil {
			return err
		}
		s.ResetPlanes()
		return nil
	}
	if err := s.Policy.PutGlobal(overlay); err != nil {
		return err
	}
	s.ResetPlanes()
	return nil
}

// ResetPlanes clears transient routing state after configuration changes.
func (s *Service) ResetPlanes() {
	if s == nil {
		return
	}
	if s.Utility != nil {
		s.Utility.Reset()
	}
	s.Refusals.Reset()
	s.cacheRefreshPolicyRev.Add(1)
	if s.CacheRefresh != nil {
		s.CacheRefresh.InvalidateAll("service_planes_reset")
		s.cacheRefreshMu.Lock()
		clear(s.cacheRefreshStanding)
		clear(s.cacheRefreshRoutes)
		s.cacheRefreshMu.Unlock()
	}
	if s.Capacity != nil {
		if s.Catalog != nil {
			s.Capacity.SetPolicy(s.Catalog.CapacityPolicy())
		}
		s.Capacity.Reset()
	}
	providerwire.ClearCommittedHistoryBoundaries()
}

// PutProvider replaces one provider atomically.
func (s *Service) PutProvider(ctx context.Context, entry ProviderEntry) error {
	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	previous, existed := s.Catalog.Get(entry.ID)
	if err := s.Catalog.Put(entry); err != nil {
		return err
	}
	if err := s.Registry.ReloadProviderMutation(ctx, entry.ID); err != nil {
		rollbackErr := s.restoreProvider(entry.ID, previous, existed)
		rollbackErr = errors.Join(rollbackErr, s.Registry.ReloadProviderMutation(ctx, entry.ID))
		return mutationRollbackError("put provider", err, rollbackErr)
	}
	s.ResetPlanes()
	return nil
}

// TrustProviderForSecrets records device-wide credential trust for the
// provider's current destination, attributed to the installing approval
// operation; a person's Settings choice passes none. It reports false when
// the provider resolves elsewhere or is already trusted.
func (s *Service) TrustProviderForSecrets(ctx context.Context, providerID, destination, operationID string) (bool, error) {
	existing, err := s.providerForTrust(providerID, destination)
	if err != nil || existing == nil || existing.SecretScreenTrust == destination {
		return false, err
	}
	entry := providerEntryOf(*existing)
	entry.SecretScreenTrust = destination
	entry.SecretScreenTrustOperation = strings.TrimSpace(operationID)
	if err := s.PutProvider(ctx, entry); err != nil {
		return false, err
	}
	return true, nil
}

// WithdrawProviderSecretTrust withdraws credential trust for the destination.
// A non-empty operationID withdraws only trust that operation installed, so a
// person's Settings choice survives an approval's rollback.
func (s *Service) WithdrawProviderSecretTrust(ctx context.Context, providerID, destination, operationID string) (bool, error) {
	existing, err := s.providerForTrust(providerID, destination)
	if err != nil || existing == nil || existing.SecretScreenTrust == "" {
		return false, err
	}
	if operationID = strings.TrimSpace(operationID); operationID != "" && existing.SecretScreenTrustOperation != operationID {
		return false, nil
	}
	entry := providerEntryOf(*existing)
	entry.SecretScreenTrust = ""
	entry.SecretScreenTrustOperation = ""
	if err := s.PutProvider(ctx, entry); err != nil {
		if operationID != "" {
			s.Catalog.WithholdSecretScreenTrustOperation(operationID)
			s.ResetPlanes()
		}
		return false, err
	}
	return true, nil
}

// WithdrawProviderSecretTrustByOperation withdraws any provider secret trust
// installed by operationID, even when the approval operation's option record
// cannot be decoded. If persisting the withdrawal fails, the trust is still
// withheld in memory so an uncommitted approval does not leave its trust in force.
func (s *Service) WithdrawProviderSecretTrustByOperation(ctx context.Context, operationID string) error {
	if s == nil || s.Catalog == nil {
		return nil
	}
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return nil
	}
	var errs []error
	for _, entry := range s.Catalog.List() {
		if entry.SecretScreenTrustOperation != operationID {
			continue
		}
		if _, err := s.WithdrawProviderSecretTrust(ctx, entry.ID, entry.SecretDestinationID(), operationID); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// providerForTrust returns nil without error when the instance does not
// resolve to the named destination.
func (s *Service) providerForTrust(providerID, destination string) (*CatalogEntry, error) {
	providerID = strings.TrimSpace(providerID)
	destination = strings.TrimSpace(destination)
	if providerID == "" || destination == "" {
		return nil, fmt.Errorf("provider trust needs a provider and a destination")
	}
	existing, ok := s.Catalog.Get(providerID)
	if !ok {
		return nil, fmt.Errorf("provider %q is not configured", providerID)
	}
	if existing.SecretDestinationID() != destination {
		return nil, nil
	}
	return &existing, nil
}

// providerEntryOf projects a resolved catalog entry back onto the local
// instance shape PutProvider stores.
func providerEntryOf(e CatalogEntry) ProviderEntry {
	entry := ProviderEntry{
		ID: e.ID, Kind: e.Kind, Label: e.Label, BaseURL: e.BaseURL, EndpointStyle: e.EndpointStyle,
		APIKeyEnv: e.APIKeyEnv, RequiresAPIKey: e.LocalRequiresAPIKey(), AmbientAuth: e.AmbientAuth,
		Models: append([]modelinfo.Entry(nil), e.Models...), LocalFree: e.LocalFree, MaxConcurrentRequests: e.MaxConcurrentRequests,
		SecretScreenTrust: e.SecretScreenTrust, SecretScreenTrustOperation: e.SecretScreenTrustOperation,
		Platforms:                   append([]string(nil), e.Platforms...),
		RejectionReasons:            e.LocalRejectionReasons(),
		AdaptiveOrchestrationEffort: e.LocalAdaptiveOrchestrationEffort,
	}
	if e.HTTPRetryOverride {
		retry := e.HTTPRetry.Clone()
		entry.HTTPRetryOverride = &retry
	}
	return entry
}

// DeleteProvider removes unreferenced provider state atomically.
func (s *Service) DeleteProvider(ctx context.Context, id string) (bool, error) {
	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	previous, existed := s.Catalog.Get(id)
	if !existed {
		return false, nil
	}
	if scopes := s.Policy.ProviderReferenceScopes(id); len(scopes) != 0 {
		return false, &ProviderInUseError{ProviderID: id, Scopes: scopes}
	}
	credential, hadCredential := s.Credentials.Get(id)
	removed, err := s.Catalog.Remove(id)
	if err != nil || !removed {
		return removed, err
	}
	if err := s.Credentials.Delete(id); err != nil {
		rollbackErr := s.restoreProvider(id, previous, true)
		rollbackErr = errors.Join(rollbackErr, s.Registry.ReloadProviderMutation(ctx, id))
		return false, mutationRollbackError("delete provider credential", err, rollbackErr)
	}
	if err := s.Registry.ReloadProviderMutation(ctx, id); err != nil {
		rollbackErr := s.restoreProvider(id, previous, true)
		if hadCredential {
			rollbackErr = errors.Join(rollbackErr, s.Credentials.Set(id, credential.Value()))
		}
		rollbackErr = errors.Join(rollbackErr, s.Registry.ReloadProviderMutation(ctx, id))
		return false, mutationRollbackError("delete provider", err, rollbackErr)
	}
	return true, nil
}

func (s *Service) SetProviderCredential(ctx context.Context, id, apiKey string) error {
	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	if _, exists := s.Catalog.Get(id); !exists {
		return &ProviderNotFoundError{ProviderID: id}
	}
	previous, existed := s.Credentials.Get(id)
	if err := s.Credentials.Set(id, apiKey); err != nil {
		return err
	}
	if err := s.Registry.ReloadProviderMutation(ctx, id); err != nil {
		var rollbackErr error
		if existed {
			rollbackErr = s.Credentials.Set(id, previous.Value())
		} else {
			rollbackErr = s.Credentials.Delete(id)
		}
		rollbackErr = errors.Join(rollbackErr, s.Registry.ReloadProviderMutation(ctx, id))
		return mutationRollbackError("set provider credential", err, rollbackErr)
	}
	return nil
}

func (s *Service) DeleteProviderCredential(ctx context.Context, id string) error {
	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	if _, exists := s.Catalog.Get(id); !exists {
		return &ProviderNotFoundError{ProviderID: id}
	}
	previous, existed := s.Credentials.Get(id)
	if err := s.Credentials.Delete(id); err != nil {
		return err
	}
	if err := s.Registry.ReloadProviderMutation(ctx, id); err != nil {
		var rollbackErr error
		if existed {
			rollbackErr = s.Credentials.Set(id, previous.Value())
		}
		rollbackErr = errors.Join(rollbackErr, s.Registry.ReloadProviderMutation(ctx, id))
		return mutationRollbackError("delete provider credential", err, rollbackErr)
	}
	return nil
}

func (s *Service) restoreProvider(id string, entry CatalogEntry, existed bool) error {
	if !existed {
		_, err := s.Catalog.Remove(id)
		return err
	}
	requires := entry.RequiresAPIKey
	var httpRetryOverride *providerretry.ProviderHTTPRetry
	if entry.HTTPRetryOverride {
		cloned := entry.HTTPRetry.Clone()
		httpRetryOverride = &cloned
	}
	return s.Catalog.Put(ProviderEntry{
		ID: entry.ID, Kind: entry.Kind, Label: entry.Label, BaseURL: entry.BaseURL,
		EndpointStyle: entry.EndpointStyle, APIKeyEnv: entry.APIKeyEnv,
		RequiresAPIKey: &requires, AmbientAuth: entry.AmbientAuth,
		Models: entry.Models, LocalFree: entry.LocalFree, MaxConcurrentRequests: entry.MaxConcurrentRequests,
		Platforms: entry.Platforms, HTTPRetryOverride: httpRetryOverride,
		RejectionReasons:            entry.LocalRejectionReasons(),
		AdaptiveOrchestrationEffort: entry.LocalAdaptiveOrchestrationEffort,
	})
}

func mutationRollbackError(action string, cause, rollback error) error {
	if rollback == nil {
		return fmt.Errorf("%s: %w", action, cause)
	}
	return fmt.Errorf("%s: %w (rollback failed: %w)", action, cause, rollback)
}

// BindSummarizer attaches this service's shared utility plane and call lifecycle.
func (s *Service) BindSummarizer(sum *RegistrySummarizer) *RegistrySummarizer {
	if s == nil || sum == nil {
		return sum
	}
	sum.Plane = s.Utility
	sum.Refusals = s.Refusals
	if sum.Registry == nil {
		sum.Registry = s.Registry
	}
	if sum.Policy == nil {
		sum.Policy = s.Policy
	}
	if sum.Lifecycle == nil {
		sum.Lifecycle = serviceCallLifecycle{svc: s}
	}
	return sum
}

type serviceCallLifecycle struct {
	svc *Service
}

func (s serviceCallLifecycle) PublishCall(ctx context.Context, ev api.LLMCallEvent) {
	if s.svc == nil || s.svc.Lifecycle == nil {
		return
	}
	s.svc.Lifecycle.PublishCall(ctx, ev)
}

// ModelPolicyToDTO emits a concrete pool selection.
func ModelPolicyToDTO(p ModelPolicy) api.ModelPolicy {
	models := make([]api.ModelRefDTO, 0, len(p.AgentPool.Models))
	for _, m := range p.AgentPool.Models {
		models = append(models, api.ModelRefDTO{ProviderID: m.ProviderID, Model: m.Model})
	}
	selection := p.AgentPool.Selection
	if selection == "" {
		selection = PoolSelectionRoundRobin
	}
	return api.ModelPolicy{
		ThinkingOverrides: thinkingOverridesToDTO(p.ThinkingOverrides),
		Coordinator:       modelRefToDTO(p.Coordinator),
		Lite:              modelRefToDTO(p.Lite),
		AgentPool: api.AgentPoolDTO{
			Selection: string(selection),
			Models:    models,
		},
	}
}

// modelRefToDTO omits a slot this layer does not assign.
func modelRefToDTO(ref ModelRef) *api.ModelRefDTO {
	if ref.ProviderID == "" {
		return nil
	}
	return &api.ModelRefDTO{ProviderID: ref.ProviderID, Model: ref.Model}
}

// ModelPolicyPatchFromDTO preserves omitted fields as nil assignments.
func ModelPolicyPatchFromDTO(d api.ModelPolicyPatch) ModelPolicyPatch {
	patch := ModelPolicyPatch{}
	if d.ThinkingOverrides != nil {
		overrides := thinkingOverridesFromDTO(*d.ThinkingOverrides)
		patch.ThinkingOverrides = &overrides
	}
	if d.Coordinator != nil {
		patch.Coordinator = &ModelRef{ProviderID: d.Coordinator.ProviderID, Model: d.Coordinator.Model}
	}
	if d.Lite != nil {
		patch.Lite = &ModelRef{ProviderID: d.Lite.ProviderID, Model: d.Lite.Model}
	}
	if d.AgentPool != nil {
		models := make([]ModelRef, 0, len(d.AgentPool.Models))
		for _, model := range d.AgentPool.Models {
			models = append(models, ModelRef{ProviderID: model.ProviderID, Model: model.Model})
		}
		patch.AgentPool = &AgentPool{
			Selection: PoolSelection(d.AgentPool.Selection),
			Models:    models,
		}
	}
	return patch
}

// ValidatePolicyModels verifies every policy assignment.
func (s *Service) ValidatePolicyModels(ctx context.Context, policy ModelPolicy) error {
	return s.validateNewAssignments(ctx, ModelPolicy{}, policy)
}

func (s *Service) validateNewAssignments(ctx context.Context, previous, updated ModelPolicy) error {
	check := func(ref ModelRef, role string) error {
		if err := s.ValidateModelRef(ctx, ref, role); err != nil {
			return fmt.Errorf("%s assignment: %w", role, err)
		}
		return nil
	}
	if updated.Coordinator != previous.Coordinator {
		if err := check(updated.Coordinator, PolicySlotCoordinator); err != nil {
			return err
		}
	}
	if updated.Lite != previous.Lite {
		if err := check(updated.Lite, PolicySlotLite); err != nil {
			return err
		}
	}
	for _, ref := range updated.AgentPool.Models {
		if slices.Contains(previous.AgentPool.Models, ref) {
			continue
		}
		if err := check(ref, PolicySlotAgentPool); err != nil {
			return err
		}
	}
	return nil
}

// ConversationPreparation supplies deterministic setup calls before a harness
// hands the unchanged conversation to its configured provider.
type ConversationPreparation interface {
	Wrap(modelcall.LLMClient) modelcall.LLMClient
}

// The first coordinator choice writes both slots in the same policy update.
func initialCoordinatorPatch(overlay ModelPolicy, patch ModelPolicyPatch) ModelPolicyPatch {
	if patch.Coordinator != nil && modelRefSet(*patch.Coordinator) && patch.Lite == nil && !modelRefSet(overlay.Coordinator) && !modelRefSet(overlay.Lite) {
		patch.Lite = patch.Coordinator
	}
	return patch
}
