package sandbox

import (
	"context"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// DatabaseAuthority bypasses the captured tool-profile snapshot only to
// revalidate the live ceiling. The captured scope can never be widened.
func (b *Boundary) DatabaseAuthority(ctx context.Context, session, profile string) (key string, visible, writable bool) {
	if b == nil {
		return "", false, false
	}
	ctx = WithSessionID(withToolProfileSnapshot(ctx, toolProfileSnapshot{}), session)
	p, ok := b.lookupProfile(ctx, profile)
	if !ok || !p.ToolAllowed("command") || p.ToolDenied("sqlite3") {
		return "", false, false
	}
	read, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	write, _ := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	key = readScopeKey(profile, SubstituteScopeGlobs(p.ReadGlobs, ScopeTokensFromContext(ctx)), b.cfg)
	return key, p.CommandEffects.Allows(read), p.CommandEffects.Allows(write)
}

// DatabasePythonAllowed rechecks both capabilities without inheriting a
// positive tool profile lookup from the invocation's earlier request.
func (b *Boundary) DatabasePythonAllowed(ctx context.Context, session, profile string) bool {
	_, read, _ := b.DatabaseAuthority(ctx, session, profile)
	if !read {
		return false
	}
	ctx = WithSessionID(withToolProfileSnapshot(ctx, toolProfileSnapshot{}), session)
	p, ok := b.lookupProfile(ctx, profile)
	return ok && p.ToolAllowed("python")
}
