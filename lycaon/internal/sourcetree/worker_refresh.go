package sourcetree

import (
	"path"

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
	singleRoot := len(mount.roots) == 1
	for _, mr := range mount.roots {
		if rootID != "" && mr.captured.ID != rootID {
			continue
		}
		targetDirs := dirs
		if len(targetDirs) == 0 {
			// Refresh all currently open directories under this root.
			targetDirs = v.openWorkerDirsLocked(workspaceKey, mr.captured.ID, singleRoot)
		}
		for _, dir := range targetDirs {
			if dir == "" {
				dir = "."
			}
			if !validAddress(Address{WorkspaceKey: workspaceKey, Root: mr.captured.ID, Path: dir}) {
				continue
			}
			if v.isWorkerDirOpenLocked(workspaceKey, mr.captured.ID, dir, singleRoot) {
				mount.loadLocked(v, mr, dir)
			}
		}
	}
	coalescer := mount.coalescer
	v.mu.Unlock()

	if coalescer != nil {
		coalescer.Trigger()
	}
}

func (v *View) isWorkerDirOpenLocked(workspaceKey, capturedRootID, dir string, singleRoot bool) bool {
	if !v.rules.At(Address{WorkspaceKey: workspaceKey, Root: workspaceKey, Path: "."}).Open {
		return false
	}
	for current := dir; ; current = path.Dir(current) {
		if current == "." {
			if singleRoot {
				return true
			}
			return v.rules.At(Address{WorkspaceKey: workspaceKey, Root: capturedRootID, Path: "."}).Open
		}
		if !v.rules.At(Address{WorkspaceKey: workspaceKey, Root: capturedRootID, Path: current}).Open {
			return false
		}
	}
}

func (v *View) openWorkerDirsLocked(workspaceKey, capturedRootID string, singleRoot bool) []string {
	var out []string
	if singleRoot || v.rules.At(Address{WorkspaceKey: workspaceKey, Root: capturedRootID, Path: "."}).Open {
		out = append(out, ".")
	}
	visitRules(v.rules.root, func(value ruleValue) {
		if value.address.WorkspaceKey == workspaceKey && value.address.Root == capturedRootID && value.address.Path != "." && value.open {
			if v.isWorkerDirOpenLocked(workspaceKey, capturedRootID, value.address.Path, singleRoot) {
				out = append(out, value.address.Path)
			}
		}
	})
	return out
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
		noteUnread(m.unread, address, listing, err)
		again := m.loading[address] && v.workerMounts[m.workspaceKey] == m &&
			v.isWorkerDirOpenLocked(m.workspaceKey, address.Root, address.Path, len(m.roots) == 1)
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
