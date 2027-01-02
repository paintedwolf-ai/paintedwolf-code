package sourcetree

import (
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/workerworkspace"
)

// unreadFolders are the folders whose last listing failed.
type unreadFolders map[Address]bool

func (u unreadFolders) note(address Address, listing sourcecatalog.DirectoryObservation, err error) {
	if err != nil || listing.Failure != "" {
		u[address] = true
	} else {
		delete(u, address)
	}
}

// open returns the folders that are still open and forgets the others.
func (u unreadFolders) open(rules *Rules) []Address {
	var folders []Address
	for address := range u {
		if rules.folderOpen(address) {
			folders = append(folders, address)
		} else {
			delete(u, address)
		}
	}
	return folders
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
	folders := v.unread.open(&v.rules)
	for _, pane := range v.live.panes {
		for _, address := range pane.unavailable {
			if v.rules.folderOpen(address) {
				folders = append(folders, address)
			}
		}
	}
	for _, mount := range v.workerMounts {
		mount.rereadLocked(v)
	}
	v.remountLocked()
	v.mu.Unlock()
	v.relist(folders)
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
