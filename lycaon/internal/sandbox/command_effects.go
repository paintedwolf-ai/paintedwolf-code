package sandbox

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// CommandAuthority is what a reader may do through command: which effects its
// programs may have, and whether they reach anything besides host records.
type CommandAuthority struct {
	Effects toolcontract.CommandEffects
	Scope   recordrelations.CommandScope
}

// Narrow keeps what both limits admit. A reader of records alone only reads.
func (a CommandAuthority) Narrow(effects toolcontract.CommandEffects, scope recordrelations.CommandScope) CommandAuthority {
	a.Effects &= effects
	a.Scope = a.Scope.Narrow(scope)
	if a.Scope == recordrelations.CommandScopeRecords {
		a.Effects &= readOnlyCommands
	}
	return a
}

var readOnlyCommands = func() toolcontract.CommandEffects {
	effects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	if err != nil {
		panic(err)
	}
	return effects
}()

// ProfileCommandAuthority returns the command authority declared for profileID in profiles.
func ProfileCommandAuthority(profiles []ToolProfile, profileID string) (CommandAuthority, error) {
	if profileID == "" {
		return CommandAuthority{}, fmt.Errorf("explicit command profile required")
	}
	for _, p := range profiles {
		if p.ID == profileID {
			return CommandAuthority{Effects: p.CommandEffects}.Narrow(p.CommandEffects, p.CommandScope), nil
		}
	}
	return CommandAuthority{}, fmt.Errorf("unknown tool profile %q", profileID)
}

// CommandAuthority reads the same effective profile snapshot as tool and path
// checks. An absent declaration admits no program operation.
func (b *Boundary) CommandAuthority(ctx context.Context, profileID string) (CommandAuthority, error) {
	if b == nil || profileID == "" {
		return CommandAuthority{}, fmt.Errorf("explicit command profile required")
	}
	profile, ok := b.lookupProfile(ctx, profileID)
	if !ok {
		return CommandAuthority{}, fmt.Errorf("unknown tool profile %q", profileID)
	}
	return ProfileCommandAuthority([]ToolProfile{profile}, profileID)
}

// CommandOperationAllowed preserves explicit profile denies across both retained
// operation identities and public command forms without requiring JSON schemas.
func (b *Boundary) CommandOperationAllowed(ctx context.Context, profileID, identity, command string) (bool, error) {
	profile, ok := b.lookupProfile(ctx, profileID)
	if !ok {
		return false, fmt.Errorf("unknown tool profile %q", profileID)
	}
	if profile.ToolDenied(identity) {
		return false, nil
	}
	if len(profile.Tools) > 0 && toolcontract.CommandFormTool(identity) && !profile.ToolAllowed(identity) {
		return false, nil
	}
	identities, err := toolcontract.CommandPolicyIdentities(command)
	if err != nil {
		return false, err
	}
	for candidate := range identities.All {
		if profile.ToolDenied(candidate) {
			return false, nil
		}
		if len(profile.Tools) > 0 && toolcontract.CommandFormTool(candidate) && !profile.ToolAllowed(candidate) {
			return false, nil
		}
	}
	return true, nil
}
