package scratch

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"slices"
)

// Hold claims a session only when its turn and background processes are idle.
type Hold func(sessionID string) (release func(), ok bool)

type chatAreas struct {
	root    WorkArea
	members []WorkArea
	names   []string
}

// Reclaim keeps all of a chat's work areas while any member can use them.
// Worker commands reach their saved rows through the root chat's directory.
// ErrProgramsLeft reports a deleted chat's folder kept for a program.
func (f *Folders) Reclaim(ctx context.Context, hold Hold) ([]string, error) {
	listed, err := f.listAreas(ctx, workAreaParents)
	if err != nil {
		return nil, err
	}
	if f.names == nil {
		return nil, ErrNameUnavailable
	}
	rows, err := f.names.WorkAreas(ctx, "")
	if err != nil {
		return nil, err
	}
	chats := map[string]*chatAreas{}
	assigned := map[string]*chatAreas{}
	for _, row := range rows {
		chat := chats[row.RootSessionID]
		if chat == nil {
			chat = &chatAreas{}
			chats[row.RootSessionID] = chat
		}
		if row.ID == row.RootSessionID {
			chat.root = row
		}
		chat.members = append(chat.members, row)
		for _, name := range []string{row.ID, row.ScratchName} {
			if name == "" {
				continue
			}
			if prior := assigned[name]; prior != nil && prior != chat {
				return nil, ErrNameUnavailable
			}
			assigned[name] = chat
		}
	}
	groups, err := f.matchAreas(ctx, listed, slices.Collect(maps.Keys(assigned)))
	if err != nil {
		return nil, err
	}
	if f.databases != nil {
		for _, name := range f.databases.Pending() {
			if _, ok := groups[name]; !ok {
				groups[name] = nil
			}
		}
	}
	var kept []string
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(groups)) {
		if chat := assigned[name]; chat != nil {
			chat.names = append(chat.names, name)
			continue
		}
		if f.keptInUse(name) {
			kept = append(kept, name)
			errs = append(errs, ErrProgramsLeft)
			continue
		}
		errs = append(errs, f.removeUnassigned(ctx, name, groups[name]))
	}
	for _, chat := range chats {
		if len(chat.names) == 0 {
			continue
		}
		cleared, err := chat.reclaim(ctx, f, hold, groups)
		if !cleared {
			kept = append(kept, chat.names...)
		}
		if err != nil && !errors.Is(err, ErrMigrationPending) {
			errs = append(errs, err)
		}
	}
	slices.Sort(kept)
	return kept, errors.Join(errs...)
}

func (chat *chatAreas) reclaim(ctx context.Context, f *Folders, hold Hold, groups map[string]listedAreas) (bool, error) {
	root := chat.root
	if root.ID == "" || root.EffectiveMode == "" || root.ScratchName == "" {
		return false, ErrNameUnavailable
	}
	for _, name := range chat.names {
		for _, a := range groups[name] {
			if filepath.Base(a.location.Rel) != name {
				return false, nil
			}
		}
	}
	release, ok := hold(root.ID)
	if !ok {
		return false, nil
	}
	releases := []func(){release}
	defer func() {
		for _, unlock := range slices.Backward(releases) {
			unlock()
		}
	}()
	current, err := f.names.WorkAreas(ctx, root.ID)
	if err != nil || !slices.Equal(current, chat.members) {
		return false, err
	}
	for _, member := range current {
		if member.ID == "" || member.ScratchName == "" || member.EffectiveMode != root.EffectiveMode {
			return false, ErrNameUnavailable
		}
		if member.ID != root.ID {
			unlock, idle := hold(member.ID)
			if !idle {
				return false, nil
			}
			releases = append(releases, unlock)
		}
		if err := f.requireMoved(member.ID, member.ScratchName); err != nil {
			return false, err
		}
	}
	// A worker created after the final read must open its database after
	// cleanup. An earlier worker is covered by the claims above.
	names := slices.Clone(chat.names)
	if !slices.Contains(names, root.ScratchName) {
		names = append(names, root.ScratchName)
		slices.Sort(names)
	}
	for _, name := range names {
		unlock, err := f.HoldDatabase(ctx, name)
		if err != nil {
			return false, err
		}
		releases = append(releases, unlock)
	}
	checked, err := f.names.WorkAreas(ctx, root.ID)
	if err != nil || !slices.Equal(current, checked) {
		return false, err
	}
	var errs []error
	for _, name := range chat.names {
		if err := f.removeAreas(ctx, name, groups[name]); err != nil {
			errs = append(errs, err)
		}
	}
	return len(errs) == 0, errors.Join(errs...)
}

func (f *Folders) removeUnassigned(ctx context.Context, name string, areas listedAreas) error {
	unlock, err := f.HoldDatabase(ctx, name)
	if err != nil {
		return err
	}
	defer unlock()
	if _, found, err := f.names.SessionFor(ctx, name); err != nil || found {
		return err
	}
	return f.removeAreas(ctx, name, areas)
}
