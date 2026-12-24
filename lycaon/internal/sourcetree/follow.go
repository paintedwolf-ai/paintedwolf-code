package sourcetree

import (
	"context"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/pathnotice"
)

// paneFolders is the open folders one pane shows. The kernel announces changes
// to them, so the pane stays right when macOS loses a file event.
type paneFolders struct {
	set *pathnotice.Set
	// at is guarded by View.mu.
	at map[string]Address
}

type shownFolder struct {
	path    string
	address Address
}

// Follow keeps the folders whose entries rows start to end show up to date until
// the pane shows other rows or Unfollow is called. Worker folders are left out:
// the worker's own changes announce themselves.
func (v *View) Follow(ctx context.Context, pane string, shown *Presentation, start, end int64) error {
	addresses, err := shown.openFolders(ctx, start, end)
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
		current.set = pathnotice.New(pathnotice.Shown, func(path string) { v.folderChanged(current, path) })
		v.live.panes[pane] = current
	}
	folders := make([]shownFolder, 0, len(addresses))
	current.at = make(map[string]Address, len(addresses))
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
	// new here is listed again.
	var unread []Address
	for _, folder := range folders {
		if added, err := current.set.Arm(folder.path); err == nil && added {
			unread = append(unread, folder.address)
		}
	}
	current.set.Keep()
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
	type target struct {
		set    *pathnotice.Set
		folder shownFolder
	}
	var targets []target
	v.mu.Lock()
	announced := false
	for _, relist := range v.live.dirty {
		announced = announced || relist
	}
	if announced {
		for _, pane := range v.live.panes {
			for path, address := range pane.at {
				targets = append(targets, target{pane.set, shownFolder{path, address}})
			}
		}
	}
	v.mu.Unlock()
	var unread []Address
	for _, t := range targets {
		if added, err := t.set.Arm(t.folder.path); err == nil && added {
			unread = append(unread, t.folder.address)
		}
	}
	v.relist(unread)
}

func (p *Presentation) openFolders(ctx context.Context, start, end int64) ([]Address, error) {
	var folders []Address
	add := func(address Address, open bool) {
		if open && address.WorkspaceKey == "" {
			folders = append(folders, address)
		}
	}
	end = min(end, p.extent.Rows)
	for offset := start; offset < end; {
		frame, err := p.Frame(ctx, FrameRequest{Offset: offset, Limit: int(min(end-offset, pagedview.MaxRows))})
		if err != nil {
			return nil, err
		}
		if offset == start {
			for _, ancestor := range frame.Ancestors {
				add(ancestor.Address, !ancestor.Deleted)
			}
		}
		for _, row := range frame.Rows {
			add(row.Address, row.Expanded && !row.Deleted)
		}
		if len(frame.Rows) == 0 {
			break
		}
		offset += int64(len(frame.Rows))
	}
	return folders, nil
}
