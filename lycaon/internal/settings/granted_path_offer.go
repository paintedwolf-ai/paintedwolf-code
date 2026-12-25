package settings

import (
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/pkg/api"
)

// GrantedPathOffers builds the duration ladder for a filesystem crossing via
// hitl.PathAccessPlan. One option per duration is returned; selectable options
// carry an authority template bound to the subject's access.
func GrantedPathOffers(action hitl.ProposedAction, target gate.FileTarget, decision *gate.Decision, _ *sensitivepath.Catalog) []hitl.ApprovalGrantOffer {
	if decision == nil {
		return nil
	}
	ceiling := decision.Reuse().Scope
	if ceiling == gate.ScopeNone || strings.TrimSpace(target.Path) == "" {
		return nil
	}
	for _, fired := range decision.Gates() {
		if fired == api.GateSecretOutbound {
			return nil
		}
	}
	abs := filepath.Clean(strings.TrimSpace(target.Path))
	if !filepath.IsAbs(abs) {
		return nil
	}
	subject, ok := hitl.SelectedFileSubject(action, target)
	if !ok {
		return nil
	}
	var creations []hitl.ApprovedWriteRootCreation
	if len(subject.Create) > 0 {
		var err error
		if creations, err = hitl.ApprovedCreationsForSubject(subject); err != nil {
			return nil
		}
	}
	plan, err := hitl.PathAccessPlan([]pathgrant.Subject{subject}, action,
		hitl.WithPathDecision(decision), hitl.WithPathCreations(subject.Path, creations))
	if err != nil {
		return nil
	}
	offers := make([]hitl.ApprovalGrantOffer, 0, len(plan.Options))
	for _, opt := range plan.Options {
		if opt.Kind != hitl.ApprovalOptionLease {
			continue
		}
		offer := hitl.ApprovalGrantOffer{
			ID:          opt.ID,
			Rung:        opt.Rung,
			Scope:       opt.Scope,
			Title:       opt.Title,
			Coverage:    opt.Coverage,
			ExpiresWhen: opt.ExpiresWhen,
			ReaskWhen:   opt.ReaskWhen,
			Subject:     gate.ReusePredicate,
			Group:       opt.Group,
			Disabled:    opt.Disabled,
			Note:        opt.Note,
			Authority:   opt.Authority,
		}
		if opt.Disabled {
			offers = append(offers, hitl.DisabledOffer(offer, opt.Note))
			continue
		}
		if len(opt.Authority) == 0 || opt.Authority[0].Grant == nil {
			continue
		}
		offer.Grant = *opt.Authority[0].Grant
		offer.ID, offer.TTLSeconds = offer.Grant.ID, offer.Grant.TTLSeconds
		offers = append(offers, offer)
	}
	return offers
}
