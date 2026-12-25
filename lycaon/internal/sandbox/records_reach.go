package sandbox

import (
	"context"
	"maps"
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
// Released selector translation is performed at load time and never at runtime.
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

// ProfileReach is what a profile may read and write of the host records under
// the denied and asked kinds. A frozen profile only narrows the live one.
func ProfileReach(
	live ToolProfile,
	frozen *ToolProfile,
	denied, asked map[recordrelations.Kind]bool,
	topology recordrelations.Topology,
) recordrelations.Reach {
	kinds := profileKinds(live)
	writes := live.WriteOperations()
	if frozen != nil {
		frozenKinds := profileKinds(*frozen)
		for k := range kinds {
			if !frozenKinds[k] {
				delete(kinds, k)
			}
		}
		frozenWrites := frozen.WriteOperations()
		maps.DeleteFunc(writes, func(op string, _ bool) bool { return !frozenWrites[op] })
	}
	// No rule or profile withdraws reading coordination from an actor inside an
	// open topology: its running rounds still have to be read and finished. The
	// denied kinds keep what the rule says either way.
	kept := func(k recordrelations.Kind) bool {
		return k == recordrelations.CoordinationKind && topology.InCoordinationTopology()
	}
	var deniedKinds map[recordrelations.Kind]bool
	for k, isDenied := range denied {
		if isDenied {
			if !kept(k) {
				delete(kinds, k)
			}
			if deniedKinds == nil {
				deniedKinds = map[recordrelations.Kind]bool{}
			}
			deniedKinds[k] = true
		}
	}
	if topology.InCoordinationTopology() {
		kinds[recordrelations.CoordinationKind] = true
	}
	var askKinds map[recordrelations.Kind]bool
	for k, isAsked := range asked {
		if isAsked && !deniedKinds[k] && !kept(k) {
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
		WriteOperations:  writes,
		DeniedKinds:      deniedKinds,
		AskKinds:         askKinds,
		CommandScope:     scope,
		RootRelations:    rootRelations,
		CommandExecution: cmdExec,
		LoopbackProbe:    loopbackProbe,
		Topology:         topology,
	}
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

// WriteOperations is what the profile may write of the host records: the
// operations that stand for a tool it grants, and those it names itself. A
// denied operation is in neither.
func (p ToolProfile) WriteOperations() map[string]bool {
	return p.writeOperations(recordrelations.All())
}

func (p ToolProfile) writeOperations(relations []recordrelations.Relation) map[string]bool {
	out := make(map[string]bool, len(p.RecordWriteOperations))
	for _, op := range p.RecordWriteOperations {
		out[op] = true
	}
	for _, rel := range relations {
		if rel.Write == nil {
			continue
		}
		for _, op := range rel.Write.Operations {
			if slices.ContainsFunc(op.ReleasedTools, p.ToolAllowed) {
				out[op.ID] = true
			}
		}
	}
	for _, op := range p.DenyRecordWriteOperations {
		delete(out, op)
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
