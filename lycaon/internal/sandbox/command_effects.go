package sandbox

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ProfileCommandEffects returns the command effects declared for profileID in profiles.
func ProfileCommandEffects(profiles []ToolProfile, profileID string) (toolcontract.CommandEffects, error) {
	if profileID == "" {
		return 0, fmt.Errorf("explicit command profile required")
	}
	for _, p := range profiles {
		if p.ID == profileID {
			return p.CommandEffects, nil
		}
	}
	return 0, fmt.Errorf("unknown tool profile %q", profileID)
}

// CommandEffects reads the same effective profile snapshot as tool and path
// checks. An absent declaration admits no program operation.
func (b *Boundary) CommandEffects(ctx context.Context, profileID string) (toolcontract.CommandEffects, error) {
	if b == nil || profileID == "" {
		return 0, fmt.Errorf("explicit command profile required")
	}
	profile, ok := b.lookupProfile(ctx, profileID)
	if !ok {
		return 0, fmt.Errorf("unknown tool profile %q", profileID)
	}
	return ProfileCommandEffects([]ToolProfile{profile}, profileID)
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

// RecordRelationAllowed reports whether profileID may read the declared record
// relation and all of its required prerequisite relations through sqlite3.
// Unknown profiles, unknown relations, and missing authority fail closed.
func (b *Boundary) RecordRelationAllowed(ctx context.Context, profileID, relation string) (bool, error) {
	if b == nil || profileID == "" {
		return false, fmt.Errorf("explicit command profile required")
	}
	profile, ok := b.lookupProfile(ctx, profileID)
	if !ok {
		return false, fmt.Errorf("unknown tool profile %q", profileID)
	}
	allowed, err := b.CommandOperationAllowed(ctx, profileID, "sqlite3", "sqlite3")
	if err != nil || !allowed {
		return false, err
	}
	return profileRecordRelationAllowed(profile, strings.TrimSpace(relation), map[string]bool{}), nil
}

func profileRecordRelationAllowed(profile ToolProfile, relation string, visited map[string]bool) bool {
	if relation == "" {
		return false
	}
	if visited[relation] {
		return true
	}
	visited[relation] = true
	rel, ok := recordrelations.Lookup(relation)
	if !ok {
		return false
	}
	if profile.ToolDenied("record:"+string(rel.Name)) || profile.ToolDenied("record_kind:"+string(rel.Kind)) {
		return false
	}
	for _, req := range rel.Requires {
		if !profileRecordRelationAllowed(profile, string(req.From.Relation), visited) {
			return false
		}
	}
	return true
}
