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
// hitl.PathAccessPlan. One option per duration is returned, each carrying an
// authority template bound to the subject's access (D9).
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
	access := pathgrant.AccessRead
	if target.Mode == gate.ModeWrite {
		access = pathgrant.AccessWrite
	}
	subject, err := pathgrant.FileToolSubject(action.Invocation.Tool, target.Path, access, target.Exists)
	if err != nil {
		return nil
	}
	var creations []hitl.ApprovedWriteRootCreation
	if len(subject.Create) > 0 {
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
		if opt.Kind != hitl.ApprovalOptionLease || len(opt.Authority) == 0 || opt.Authority[0].Grant == nil {
			continue
		}
		grant := *opt.Authority[0].Grant
		offer := hitl.ApprovalGrantOffer{
			ID:          grant.ID,
			Rung:        opt.Rung,
			Scope:       opt.Scope,
			Title:       opt.Title,
			Coverage:    opt.Coverage,
			ExpiresWhen: opt.ExpiresWhen,
			ReaskWhen:   opt.ReaskWhen,
			TTLSeconds:  grant.TTLSeconds,
			Subject:     gate.ReusePredicate,
			Grant:       grant,
			Authority:   opt.Authority,
			Group:       opt.Group,
			Disabled:    opt.Disabled,
			Note:        opt.Note,
		}
		offers = append(offers, offer)
	}
	return offers
}
