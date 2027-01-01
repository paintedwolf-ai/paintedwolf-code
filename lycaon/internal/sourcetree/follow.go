package sourcetree

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/pathnotice"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
)

// paneFolders is the open folders one pane shows. The kernel announces changes
// to them, so the pane stays right when macOS loses a file event.
type paneFolders struct {
	set *pathnotice.Set
	// at is guarded by View.mu.
	at map[string]Address
	// unavailable names the shown folders without a listing, guarded by View.mu.
	unavailable []Address
}

type shownFolder struct {
	path    string
	address Address
}

// Follow keeps the folders whose entries rows start to end show up to date until
// the pane shows other rows, Unfollow is called, or the view closes (outlasting
// the 30s ViewportInterests window because a stationary pane sends no requests).
// Worker folders are left out: the worker's own changes announce themselves.
func (v *View) Follow(ctx context.Context, pane string, shown *Presentation, start, end int64) error {
	addresses, unavailable, err := shown.openFolders(ctx, start, end)
	if err != nil {
		return err
	}
	v.live.following.Lock()
	defer v.live.following.Unlock()
	v.mu.Lock()
	// A later request for the pane cancels ctx.
	if v.closed || ctx.Err() != nil {
		v.mu.Unlock()
		return ctx.Err()
	}
	current := v.live.panes[pane]
	if current == nil {
		current = &paneFolders{}
		current.set = pathnotice.New(func(path string) { v.folderChanged(current, path) })
		v.live.panes[pane] = current
	}
	folders := make([]shownFolder, 0, len(addresses))
	current.at = make(map[string]Address, len(addresses))
	current.unavailable = unavailable
	for _, address := range addresses {
		root, ok := v.roots[address.Root]
		if !ok {
			continue
		}
		path := filepath.Join(root.Path, filepath.FromSlash(address.Path))
		current.at[path] = address
		folders = append(folders, shownFolder{path, address})
	}
	v.mu.Unlock()

	// The rows were read before their folders were followed, so a folder that is
	// newly followed or could not be followed at the limit is listed again once.
	paths := make([]string, 0, len(folders))
	byPath := make(map[string]Address, len(folders))
	for _, folder := range folders {
		paths = append(paths, folder.path)
		byPath[folder.path] = folder.address
	}
	res := current.set.Follow(paths)
	unread := make([]Address, 0, len(res.Added)+len(res.Missed))
	for _, path := range res.Added {
		if addr, ok := byPath[path]; ok {
			unread = append(unread, addr)
		}
	}
	for path, missErr := range res.Missed {
		if errors.Is(missErr, pathnotice.ErrLimit) {
			if addr, ok := byPath[path]; ok {
				unread = append(unread, addr)
			}
		}
	}
	v.relist(unread)
	return nil
}

// Unfollow ends Follow for a pane that no longer shows the tree.
func (v *View) Unfollow(pane string) {
	v.live.following.Lock()
	defer v.live.following.Unlock()
	if current := v.live.panes[pane]; current != nil {
		current.set.Close()
		delete(v.live.panes, pane)
	}
}

func (v *View) unfollowAll() {
	v.live.following.Lock()
	defer v.live.following.Unlock()
	for pane, current := range v.live.panes {
		current.set.Close()
		delete(v.live.panes, pane)
	}
}

func (v *View) folderChanged(pane *paneFolders, path string) {
	v.mu.Lock()
	address, ok := pane.at[path]
	v.mu.Unlock()
	if ok {
		v.relist([]Address{address})
	}
}

func (v *View) relist(addresses []Address) {
	if len(addresses) == 0 {
		return
	}
	v.mu.Lock()
	for _, address := range addresses {
		v.live.dirty[address] = true
	}
	v.mu.Unlock()
	v.wakeLive()
}

// refollow follows whatever now has the names of the shown folders once one of
// them changed. It must come before they are listed. A folder whose name has
// gone is followed again after its parent announces the name.
func (v *View) refollow() {
	v.live.following.Lock()
	defer v.live.following.Unlock()
	type paneTargets struct {
		set     *pathnotice.Set
		folders []shownFolder
	}
	var panes []paneTargets
	v.mu.Lock()
	announced := false
	for _, relist := range v.live.dirty {
		announced = announced || relist
	}
	if announced {
		for _, pane := range v.live.panes {
			folders := make([]shownFolder, 0, len(pane.at))
			for path, address := range pane.at {
				folders = append(folders, shownFolder{path, address})
			}
			panes = append(panes, paneTargets{pane.set, folders})
		}
	}
	v.mu.Unlock()
	var unread []Address
	for _, pane := range panes {
		paths := make([]string, 0, len(pane.folders))
		byPath := make(map[string]Address, len(pane.folders))
		for _, folder := range pane.folders {
			paths = append(paths, folder.path)
			byPath[folder.path] = folder.address
		}
		res := pane.set.Follow(paths)
		for _, path := range res.Added {
			if addr, ok := byPath[path]; ok {
				unread = append(unread, addr)
			}
		}
	}
	v.relist(unread)
}

// openFolders names the folders open on rows start to end, and those of them
// that show no listing because it could not be read.
func (p *Presentation) openFolders(ctx context.Context, start, end int64) ([]Address, []Address, error) {
	var folders, unavailable []Address
	add := func(address Address, open bool) {
		if open && address.WorkspaceKey == "" {
			folders = append(folders, address)
		}
	}
	end = min(end, p.extent.Rows)
	for offset := start; offset < end; {
		frame, err := p.Frame(ctx, FrameRequest{Offset: offset, Limit: int(min(end-offset, pagedview.MaxRows))})
		if err != nil {
			return nil, nil, err
		}
		if offset == start {
			for _, ancestor := range frame.Ancestors {
				add(ancestor.Address, !ancestor.Deleted)
			}
		}
		for _, row := range frame.Rows {
			add(row.Address, row.Expanded && !row.Deleted)
			if row.Kind == sourcecatalog.DirectoryUnavailable && row.Address.WorkspaceKey == "" {
				unavailable = append(unavailable, row.Address)
			}
		}
		if len(frame.Rows) == 0 {
			break
		}
		offset += int64(len(frame.Rows))
	}
	return folders, unavailable, nil
}
