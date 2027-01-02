package sourcetree

import (
	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
)

// RefreshWorkerWorkspace re-enumerates opened directories and coalesces a
// change-mark recomputation for a disclosed worker workspace.
// Collapsed workspaces are ignored without acquiring leases or running scans.
func (v *View) RefreshWorkerWorkspace(workspaceKey string, rootID string, dirs []string) {
	v.mu.Lock()
	if v.closed {
		v.mu.Unlock()
		return
	}
	mount := v.workerMounts[workspaceKey]
	if mount == nil {
		v.mu.Unlock()
		return
	}
	mount.refreshLocked(v, rootID, dirs)
	coalescer := mount.coalescer
	v.mu.Unlock()

	if coalescer != nil {
		coalescer.Trigger()
	}
}

// refreshLocked lists the open folders among dirs again, or every open folder
// when dirs names none.
func (m *workerMount) refreshLocked(v *View, rootID string, dirs []string) {
	singleRoot := len(m.roots) == 1
	for _, mr := range m.roots {
		if rootID != "" && mr.captured.ID != rootID {
			continue
		}
		targetDirs := dirs
		if len(targetDirs) == 0 {
			// Refresh all currently open directories under this root.
			targetDirs = v.rules.openWorkerFolders(m.workspaceKey, mr.captured.ID, singleRoot)
		}
		for _, dir := range targetDirs {
			if dir == "" {
				dir = "."
			}
			if !validAddress(Address{WorkspaceKey: m.workspaceKey, Root: mr.captured.ID, Path: dir}) {
				continue
			}
			if v.rules.workerFolderOpen(m.workspaceKey, mr.captured.ID, dir, singleRoot) {
				m.loadLocked(v, mr, dir)
			}
		}
	}
}

// rereadLocked lists the open folders again whose last listing failed.
func (m *workerMount) rereadLocked(v *View) {
	for address := range m.unread {
		if !v.rules.workerFolderOpen(m.workspaceKey, address.Root, address.Path, len(m.roots) == 1) {
			delete(m.unread, address)
			continue
		}
		for _, root := range m.roots {
			if root.captured.ID == address.Root {
				m.loadLocked(v, root, address.Path)
			}
		}
	}
}

// A committed listing can already be visible while ObserveDirectory is
// returning. A refresh during that window needs a new read after this one.
func (m *workerMount) loadLocked(v *View, root mountedWorkerRoot, dir string) {
	address := Address{WorkspaceKey: m.workspaceKey, Root: root.captured.ID, Path: dir}
	if _, reading := m.loading[address]; reading {
		m.loading[address] = true
		return
	}
	m.loading[address] = false
	v.workers.Add(1)
	go m.observe(v, address, root.surrogate)
}

func (m *workerMount) observe(v *View, address Address, root sourcecatalog.Root) {
	defer v.workers.Done()
	for {
		listing, err := v.catalog.Directories.ObserveDirectory(v.ctx, v.scope.Project, root, address.Path,
			sourcecatalog.DirectoryRead{Priority: backgroundwork.PriorityInteractive})
		v.mu.Lock()
		m.unread.note(address, listing, err)
		again := m.loading[address] && v.workerMounts[m.workspaceKey] == m &&
			v.rules.workerFolderOpen(m.workspaceKey, address.Root, address.Path, len(m.roots) == 1)
		if again {
			m.loading[address] = false
		} else {
			delete(m.loading, address)
		}
		v.mu.Unlock()
		if v.notify != nil {
			v.notify()
		}
		if !again {
			return
		}
	}
}
