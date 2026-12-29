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
	command := toolcontract.SessionDatabaseCommand()
	if command == "" || !p.ToolAllowed("command") || p.ToolDenied(command) {
		return databaseCeiling{}
	}
	read, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	write, _ := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	return databaseCeiling{
		key:    resolveScope(ctx, p.ReadGlobs).readKey(p.ID, b.cfg),
		read:   p.CommandEffects.Allows(read),
		write:  p.CommandEffects.Allows(write),
		python: p.ToolAllowed("python"),
	}
}

// resolveProfiles compares the frozen actor with the current policy, even
// when the prompt is being delivered by a different parent or worker.
func (b *Boundary) resolveProfiles(ctx context.Context, session, profile string) (ToolProfile, *ToolProfile, bool) {
	if b == nil {
		return ToolProfile{}, nil, false
	}
	snap, pinned := toolProfileSnapshotFromContext(ctx)
	if pinned && (snap.boundary != b || snap.profile.ID != profile || snap.missing || snap.session != session) {
		return ToolProfile{}, nil, false
	}
	liveCtx := WithSessionID(withToolProfileSnapshot(ctx, toolProfileSnapshot{}), session)
	p, ok := b.lookupProfile(liveCtx, profile)
	if !ok {
		return ToolProfile{}, nil, false
	}
	if pinned {
		return p, &snap.profile, true
	}
	return p, nil, true
}

// PythonFolderAllowed is independent of SQL and never grants file access.
func (b *Boundary) PythonFolderAllowed(ctx context.Context, session, profile string) bool {
	live, frozen, ok := b.resolveProfiles(ctx, session, profile)
	return ok && live.ToolAllowed("python") && (frozen == nil || frozen.ToolAllowed("python"))
}

// The invocation and live scope must agree, even when a worker inherited
// a frozen profile. Neither can grant access lost by the other. Python is
// an additional restriction independent of ordinary SQL availability.
func (b *Boundary) databaseAuthority(ctx context.Context, session, profile string) databaseCeiling {
	p, snapshot, ok := b.resolveProfiles(ctx, session, profile)
	if !ok {
		return databaseCeiling{}
	}
	live := b.databaseCeiling(ctx, p)
	if snapshot != nil {
		frozen := b.databaseCeiling(ctx, *snapshot)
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
