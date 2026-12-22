package sandbox

import (
	"context"
	"slices"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// RecordsApprovalRuleSource resolves effective records-category approval rule
// overrides (denied and asked kinds) for a project/session invocation.
// Returning ok=false signals that approval rules are unavailable.
type RecordsApprovalRuleSource func(
	ctx context.Context,
	projectID, projectDir, sessionID, profileID string,
) (denied, asked map[recordrelations.Kind]bool, ok bool)

// RecordsApprovalOverrides returns effective records-category deny/ask overrides
// from the bound invocation approval owner, or ok=false when unavailable.
func (b *Boundary) RecordsApprovalOverrides(
	ctx context.Context,
	projectID, projectDir, sessionID, profileID string,
) (denied, asked map[recordrelations.Kind]bool, ok bool) {
	if b == nil || b.recordsRules == nil {
		return nil, nil, false
	}
	return b.recordsRules(ctx, projectID, projectDir, sessionID, profileID)
}

// EffectiveRecordsReach binds the single effective SD04 records reach decision
// from both the pinned profile and effective records-category approval rules.
// Returns ok=false when approval rules or profile resolution are unavailable.
func (b *Boundary) EffectiveRecordsReach(
	ctx context.Context,
	projectID, projectDir, sessionID, profileID string,
	topology recordrelations.Topology,
) (recordrelations.Reach, bool) {
	denied, asked, rulesOK := b.RecordsApprovalOverrides(ctx, projectID, projectDir, sessionID, profileID)
	if !rulesOK {
		return recordrelations.Reach{}, false
	}
	return b.RecordsReach(ctx, sessionID, profileID, denied, asked, topology)
}

// ProfileRecordsReach computes the pinned effective record reach for
// session/profile without caller-supplied approval rule overrides.
func (b *Boundary) ProfileRecordsReach(
	ctx context.Context,
	session, profile string,
	topology recordrelations.Topology,
) (recordrelations.Reach, bool) {
	return b.RecordsReach(ctx, session, profile, nil, nil, topology)
}

// RecordsReach computes the pinned effective record reach for session/profile
// from the intersection of the live and frozen profile (so neither can widen
// access lost by the other), further tightened by denied/asked record-kind rules.
func (b *Boundary) RecordsReach(
	ctx context.Context,
	session, profile string,
	denied, asked map[recordrelations.Kind]bool,
	topology recordrelations.Topology,
) (recordrelations.Reach, bool) {
	live, frozen, ok := b.resolveProfiles(ctx, session, profile)
	if !ok {
		return recordrelations.Reach{}, false
	}
	kinds := profileKinds(live)
	if frozen != nil {
		frozenKinds := profileKinds(*frozen)
		for k := range kinds {
			if !frozenKinds[k] {
				delete(kinds, k)
			}
		}
	}
	for k, isDenied := range denied {
		if isDenied {
			delete(kinds, k)
		}
	}
	var askKinds map[recordrelations.Kind]bool
	for k, isAsked := range asked {
		if isAsked && kinds[k] {
			if askKinds == nil {
				askKinds = map[recordrelations.Kind]bool{}
			}
			askKinds[k] = true
		}
	}

	scope := live.CommandScope
	rootRelations := slices.Clone(live.RootRelations)
	if frozen != nil {
		if frozen.CommandScope == recordrelations.CommandScopeRecords {
			scope = recordrelations.CommandScopeRecords
			if live.CommandScope == recordrelations.CommandScopeRecords {
				rootRelations = intersectStrings(rootRelations, frozen.RootRelations)
			} else {
				rootRelations = slices.Clone(frozen.RootRelations)
			}
		}
	}

	extExec, _ := toolcontract.NewCommandEffects(toolcontract.CommandExternalExec)
	cmdExec := scope != recordrelations.CommandScopeRecords && live.ToolAllowed("command") && live.CommandEffects.Allows(extExec)
	if frozen != nil {
		cmdExec = cmdExec && frozen.ToolAllowed("command") && frozen.CommandEffects.Allows(extExec)
	}
	loopbackProbe := cmdExec || profileHasLoopbackProbe(live)
	if frozen != nil {
		loopbackProbe = loopbackProbe && (cmdExec || profileHasLoopbackProbe(*frozen))
	}

	return recordrelations.Reach{
		Kinds:            kinds,
		AskKinds:         askKinds,
		CommandScope:     scope,
		RootRelations:    rootRelations,
		CommandExecution: cmdExec,
		LoopbackProbe:    loopbackProbe,
		Topology:         topology,
	}, true
}

func profileKinds(p ToolProfile) map[recordrelations.Kind]bool {
	if p.Records == nil {
		return recordrelations.AllKinds()
	}
	out := make(map[recordrelations.Kind]bool, len(p.Records))
	for _, k := range p.Records {
		out[k] = true
	}
	return out
}

func profileHasLoopbackProbe(p ToolProfile) bool {
	return slices.Contains(p.WaitConditions, "http_ready") || slices.Contains(p.WaitConditions, "port_ready")
}

func intersectStrings(a, b []string) []string {
	var out []string
	for _, s := range a {
		if slices.Contains(b, s) {
			out = append(out, s)
		}
	}
	return out
}
