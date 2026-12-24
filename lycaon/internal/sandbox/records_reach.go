package sandbox

import (
	"context"
	"slices"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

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
	return ProfileReach(live, frozen, denied, asked, topology), true
}

// ProfileReach is what a profile may read of the host records under the denied
// and asked kinds. A frozen profile only narrows the live one.
func ProfileReach(
	live ToolProfile,
	frozen *ToolProfile,
	denied, asked map[recordrelations.Kind]bool,
	topology recordrelations.Topology,
) recordrelations.Reach {
	kinds := profileKinds(live)
	if frozen != nil {
		frozenKinds := profileKinds(*frozen)
		for k := range kinds {
			if !frozenKinds[k] {
				delete(kinds, k)
			}
		}
	}
	var deniedKinds map[recordrelations.Kind]bool
	for k, isDenied := range denied {
		if isDenied {
			delete(kinds, k)
			if deniedKinds == nil {
				deniedKinds = map[recordrelations.Kind]bool{}
			}
			deniedKinds[k] = true
		}
	}
	var askKinds map[recordrelations.Kind]bool
	for k, isAsked := range asked {
		if isAsked && !deniedKinds[k] {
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
		DeniedKinds:      deniedKinds,
		AskKinds:         askKinds,
		Withheld:         relationsWithoutTool(live, frozen),
		CommandScope:     scope,
		RootRelations:    rootRelations,
		CommandExecution: cmdExec,
		LoopbackProbe:    loopbackProbe,
		Topology:         topology,
	}
}

// relationsWithoutTool lists the relations whose required tool the live or the
// frozen profile does not allow.
func relationsWithoutTool(live ToolProfile, frozen *ToolProfile) map[recordrelations.Name]bool {
	out := map[recordrelations.Name]bool{}
	for _, rel := range recordrelations.All() {
		if rel.RequiresTool == "" {
			continue
		}
		if !live.ToolAllowed(rel.RequiresTool) || frozen != nil && !frozen.ToolAllowed(rel.RequiresTool) {
			out[rel.Name] = true
		}
	}
	return out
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
