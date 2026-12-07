package settings

import (
	"os"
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
	folder := isFolderFileTool(action.Invocation.Tool, target)
	subject, err := pathgrant.FileToolSubject(target.Path, access, folder)
	if err != nil {
		return nil
	}
	plan, err := hitl.PathAccessPlan([]pathgrant.Subject{subject}, action, hitl.WithPathDecision(decision))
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
		}
		if opt.Disabled {
			offer = hitl.DisabledOffer(offer, opt.Note)
		}
		offers = append(offers, offer)
	}
	return offers
}

func isFolderFileTool(tool string, target gate.FileTarget) bool {
	switch strings.TrimSpace(tool) {
	case "mkdir", "list_dir":
		return true
	}
	if target.Exists != nil && !*target.Exists {
		return false
	}
	canonical := pathgrant.Canonical(target.Path)
	if canonical == "" {
		return false
	}
	info, err := os.Lstat(canonical)
	return err == nil && info.IsDir()
}
