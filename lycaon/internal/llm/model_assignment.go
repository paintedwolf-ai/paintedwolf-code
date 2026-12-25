package llm

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/modelinfo"
)

// ModelAssignmentError carries only host-authored reasons, never provider errors.
type ModelAssignmentError struct {
	Ref    ModelRef
	Role   string
	Code   string
	Reason string
}

func (e *ModelAssignmentError) Error() string {
	return fmt.Sprintf("%s assignment of %q from %q failed: %s", e.Role, e.Ref.Model, e.Ref.ProviderID, e.Reason)
}

// ValidateModelRef verifies one role assignment.
func (s *Service) ValidateModelRef(ctx context.Context, ref ModelRef, role string) error {
	ref.ProviderID = strings.TrimSpace(ref.ProviderID)
	ref.Model = strings.TrimSpace(ref.Model)
	reject := func(code, reason string) error {
		return &ModelAssignmentError{Ref: ref, Role: role, Code: code, Reason: reason}
	}
	if ref.ProviderID == "" {
		if ref.Model != "" {
			return reject("missing_provider", "Select a provider.")
		}
		return nil
	}
	if ref.Model == "" {
		return reject("missing_model", "Select a model.")
	}
	if s == nil || s.Catalog == nil || s.Registry == nil {
		return reject("settings_unavailable", "Configure AI providers first.")
	}
	provider, ok := s.Catalog.Get(ref.ProviderID)
	if !ok {
		return reject("unknown_provider", "This provider is no longer configured. Choose another provider.")
	}
	resolved := s.Registry.resolveSelectedModel(ctx, ref.ProviderID, ref.Model)
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, model := range resolved.Models {
		if !modelinfo.EquivalentID(provider.Kind, model.ID, ref.Model) {
			continue
		}
		eligibility := ModelRoleEligibility(provider.Kind, model, role, s.Registry.RoleExclusions())
		if !eligibility.Selectable {
			return reject(eligibility.Code, eligibility.Reason)
		}
		return nil
	}
	return s.unassignableModelError(provider.Kind, ref, role, resolved)
}

func (s *Service) unassignableModelError(kind string, ref ModelRef, role string, resolved mergeResult) error {
	for _, refused := range resolved.Refused {
		if modelinfo.EquivalentID(kind, refused.ID, ref.Model) {
			return &ModelAssignmentError{Ref: ref, Role: role, Code: "not_served", Reason: "The provider lists this model but does not serve it."}
		}
	}
	if _, ok := s.Refusals.Refused(ref.ProviderID, ref.Model); ok {
		return &ModelAssignmentError{Ref: ref, Role: role, Code: "provider_refused", Reason: "The provider refused this model. Check access or choose another model."}
	}
	if resolved.DiscoveryError != nil {
		return &ModelCatalogUnavailableError{ProviderID: ref.ProviderID, Model: ref.Model, Role: role, Cause: resolved.DiscoveryError}
	}
	return &ModelAssignmentError{Ref: ref, Role: role, Code: "unknown_model", Reason: "The model is missing from the provider catalog. Refresh the provider or choose another model."}
}
