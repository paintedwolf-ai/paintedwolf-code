package sandbox

import (
	"context"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ProfileRecordsReach intersects the live and pinned profiles. Neither
// can restore access withheld by the other.
func (b *Boundary) ProfileRecordsReach(
	ctx context.Context,
	session, profile string,
	topology recordrelations.Topology,
) (recordrelations.Reach, bool) {
	live, frozen, ok := b.resolveProfiles(ctx, session, profile)
	if !ok {
		return recordrelations.Reach{}, false
	}
	return ProfileReach(live, frozen, topology), true
}

// PinnedRecordsReach returns records reach from the snapshot already pinned on
// ctx; it describes what a turn is shown and grants nothing.
func (b *Boundary) PinnedRecordsReach(
	ctx context.Context,
	session, profile string,
	topology recordrelations.Topology,
) (recordrelations.Reach, bool) {
	if b == nil {
		return recordrelations.Reach{}, false
	}
	snap, pinned := toolProfileSnapshotFromContext(ctx)
	if !pinned || snap.boundary != b || snap.profile.ID != profile || snap.missing || snap.session != session {
		return recordrelations.Reach{}, false
	}
	return ProfileReach(snap.profile, &snap.profile, topology), true
}

// ProfileReach is what a profile may read and write of the host records. A frozen profile only narrows the live one.
func ProfileReach(
	live ToolProfile,
	frozen *ToolProfile,
	topology recordrelations.Topology,
) recordrelations.Reach {
	kinds := ProfileRecordKinds(live)
	writes := live.WriteOperations()
	if frozen != nil {
		frozenKinds := ProfileRecordKinds(*frozen)
		for k := range kinds {
			if !frozenKinds[k] {
				delete(kinds, k)
			}
		}
		frozenWrites := frozen.WriteOperations()
		maps.DeleteFunc(writes, func(op string, _ bool) bool { return !frozenWrites[op] })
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
	profileCmdExec := func(p ToolProfile) bool {
		return p.CommandScope != recordrelations.CommandScopeRecords && p.ToolAllowed("command") && p.CommandEffects.Allows(extExec)
	}
	liveCmdExec := profileCmdExec(live)
	cmdExec := liveCmdExec
	loopbackProbe := liveCmdExec || profileHasLoopbackProbe(live)
	if frozen != nil {
		frozenCmdExec := profileCmdExec(*frozen)
		cmdExec = cmdExec && frozenCmdExec
		loopbackProbe = loopbackProbe && (frozenCmdExec || profileHasLoopbackProbe(*frozen))
	}

	return recordrelations.Reach{
		Kinds:            kinds,
		Withheld:         relationsWithoutTool(live, frozen),
		WriteOperations:  writes,
		CommandScope:     scope,
		WithoutFolder:    live.WithoutFolder || frozen != nil && frozen.WithoutFolder,
		RootRelations:    rootRelations,
		CommandExecution: cmdExec,
		LoopbackProbe:    len(kinds) > 0 && loopbackProbe,
		Topology:         topology,
	}
}

var recordsOnlyEffects, _ = toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandNetworkEgress)

// forRecordsOnly is p for a session without a folder: a command reads and writes
// the host's records as p allows, and reaches no file, program or local endpoint.
// The network effect stays for the tools that fetch; no records command uses it.
func (p ToolProfile) forRecordsOnly() ToolProfile {
	if p.CommandScope != recordrelations.CommandScopeRecords {
		p.CommandScope, p.RootRelations, p.WithoutFolder = recordrelations.CommandScopeRecords, nil, true
	}
	loopback, _ := toolcontract.NewCommandTokens(toolcontract.TokenLoopbackProbe)
	p.CommandEffects = p.CommandEffects.RestrictClasses(recordsOnlyEffects) &^ loopback
	return p
}

// ProfilesFor is the one place where a missing folder narrows a session's profiles.
func ProfilesFor(profiles []ToolProfile, hasFolder bool) []ToolProfile {
	out := slices.Clone(profiles)
	if !hasFolder {
		for i := range out {
			out[i] = out[i].forRecordsOnly()
		}
	}
	return out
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

// ProfileRecordKinds returns the effective record kinds allowed by p.
func ProfileRecordKinds(p ToolProfile) map[recordrelations.Kind]bool {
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
// operations it grants without those it denies.
func (p ToolProfile) WriteOperations() map[string]bool {
	out := make(map[string]bool, len(p.RecordWriteOperations))
	for _, op := range p.RecordWriteOperations {
		out[op] = true
	}
	for _, op := range p.DenyRecordWriteOperations {
		delete(out, op)
	}
	return out
}

func profileHasLoopbackProbe(p ToolProfile) bool {
	return slices.Contains(p.CommandEffects.Tokens(), toolcontract.TokenLoopbackProbe)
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

// CoordinationAllowed checks the two participants independently. An invocation
// pins its caller, not the worker profile that will be resolved for a new job.
func (b *Boundary) CoordinationAllowed(ctx context.Context, session, profile string, worker bool) (bool, bool) {
	if worker {
		ctx = withToolProfileSnapshot(ctx, toolProfileSnapshot{})
	}
	reach, known := b.ProfileRecordsReach(ctx, session, profile, recordrelations.Topology{})
	return known && reach.AllowedKind(recordrelations.CoordinationKind), known
}
