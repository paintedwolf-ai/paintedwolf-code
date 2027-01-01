package sourcetree

import (
	"path"

	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/workerworkspace"
)

func noteUnread(unread map[Address]bool, address Address, listing sourcecatalog.DirectoryObservation, err error) {
	if err != nil || listing.Failure != "" {
		unread[address] = true
	} else {
		delete(unread, address)
	}
}

// RereadUnread reads open folders again whose last listing failed, and leases
// open workers again that have no mount. The system does not announce that a
// folder can be read again, so whoever shows the view calls this as it reads.
func (v *View) RereadUnread() {
	v.mu.Lock()
	if v.closed {
		v.mu.Unlock()
		return
	}
	var folders []Address
	for address := range v.unread {
		if v.folderOpenLocked(address) {
			folders = append(folders, address)
		} else {
			delete(v.unread, address)
		}
	}
	for _, pane := range v.live.panes {
		for _, address := range pane.unavailable {
			if v.folderOpenLocked(address) {
				folders = append(folders, address)
			}
		}
	}
	for key, mount := range v.workerMounts {
		for address := range mount.unread {
			if !v.isWorkerDirOpenLocked(key, address.Root, address.Path, len(mount.roots) == 1) {
				delete(mount.unread, address)
				continue
			}
			for _, root := range mount.roots {
				if root.captured.ID == address.Root {
					mount.loadLocked(v, root, address.Path)
				}
			}
		}
	}
	v.remountLocked()
	v.mu.Unlock()
	v.relist(folders)
}

func (v *View) folderOpenLocked(address Address) bool {
	if _, known := v.roots[address.Root]; !known {
		return false
	}
	for current := address; ; current.Path = path.Dir(current.Path) {
		if !v.rules.At(current).Open {
			return false
		}
		if current.Path == "." {
			return true
		}
	}
}

func (v *View) remountLocked() {
	if v.remounting || v.workerResolver == nil {
		return
	}
	var keys []string
	for key, worker := range v.workersByKey {
		if worker.State == workerworkspace.StateReady && v.workerMounts[key] == nil && v.rules.At(workerRowAddress(key)).Open {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return
	}
	v.remounting = true
	v.workers.Add(1)
	go func() {
		defer v.workers.Done()
		for _, key := range keys {
			if v.ensureWorkerMount(v.ctx, key) == nil {
				v.RefreshWorkerWorkspace(key, "", nil)
			}
		}
		v.mu.Lock()
		v.remounting = false
		v.mu.Unlock()
	}()
}
