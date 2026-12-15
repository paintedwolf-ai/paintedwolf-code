package sandbox

import (
	"context"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

type databaseCeiling struct {
	key                 string
	read, write, python bool
}

func (b *Boundary) databaseCeiling(ctx context.Context, p ToolProfile) databaseCeiling {
	if !p.ToolAllowed("command") || p.ToolDenied("sqlite3") {
		return databaseCeiling{}
	}
	read, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	write, _ := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	return databaseCeiling{
		key:    readScopeKey(p.ID, SubstituteScopeGlobs(p.ReadGlobs, ScopeTokensFromContext(ctx)), b.cfg),
		read:   p.CommandEffects.Allows(read),
		write:  p.CommandEffects.Allows(write),
		python: p.ToolAllowed("python"),
	}
}

// The invocation and live scope must agree, even when a worker inherited
// a frozen profile. Neither can grant access lost by the other. Python is
// an additional restriction independent of ordinary SQL availability.
func (b *Boundary) databaseAuthority(ctx context.Context, session, profile string) databaseCeiling {
	if b == nil {
		return databaseCeiling{}
	}
	snap, pinned := toolProfileSnapshotFromContext(ctx)
	if pinned && (snap.boundary != b || snap.profile.ID != profile || snap.missing || snap.session != session) {
		return databaseCeiling{}
	}
	liveCtx := WithSessionID(withToolProfileSnapshot(ctx, toolProfileSnapshot{}), session)
	p, ok := b.lookupProfile(liveCtx, profile)
	if !ok {
		return databaseCeiling{}
	}
	live := b.databaseCeiling(liveCtx, p)
	if pinned {
		frozen := b.databaseCeiling(ctx, snap.profile)
		if frozen.key != live.key || frozen.read != live.read || frozen.write != live.write {
			return databaseCeiling{}
		}
		live.python = live.python && frozen.python
	}
	return live
}

// DatabaseAuthority revalidates the current command surface for a database lease.
func (b *Boundary) DatabaseAuthority(ctx context.Context, session, profile string) (key string, visible, writable bool) {
	c := b.databaseAuthority(ctx, session, profile)
	return c.key, c.read, c.write
}

// DatabasePythonAllowed evaluates both capabilities against one live lookup.
func (b *Boundary) DatabasePythonAllowed(ctx context.Context, session, profile string) bool {
	c := b.databaseAuthority(ctx, session, profile)
	return c.read && c.python
}
