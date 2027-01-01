package fspath

import (
	"os"
	"time"
)

// measuredFileSystems lists the file systems on which a change floor holds,
// with what was observed there. An entry on any other file system never
// settles, so whatever depends on it is read again.
//
// Overlay is absent because a floor fails there: it grants a read lease while
// a writable mapping of the file is live, and stores through that mapping leave
// ctime alone.
var measuredFileSystems = map[string]string{
	"ext4":  "Linux 7.0: the first store through each new mapping moves ctime; a write after ctime passed the coarse clock always moves it",
	"tmpfs": "Linux 7.0: as ext4",
	"btrfs": "Linux 7.0: as ext4, also with compression and without copy-on-write",
	"xfs":   "Linux 7.0: as ext4, except that swapping two files keeps both ctimes; the file number at each path changes instead",
	"apfs":  "Darwin 27.2: a write always moves ctime; mapped stores move it when flushed or unmapped",
}

func measuredFileSystem(name string) bool { return measuredFileSystems[name] != "" }

// ChangeFloor is what the platform promised just before an entry was read: a
// later change must give it a change time at or after the floor. The zero
// value promises nothing.
type ChangeFloor struct {
	at    int64
	known bool
}

// Settles reports whether an unchanged observation proves an unchanged entry.
// The floor is taken before the observation, and the observation before the
// read. Unchanged means that the whole observation is equal: when two entries
// change places, XFS keeps both change times and only the identities differ.
//
// A change time without a fraction of a second may come from a file system
// that rounds it, where a later change can round to the same value.
func (f ChangeFloor) Settles(seen FileObservation) bool {
	return f.known && seen.Known && seen.Changed > 0 && seen.Changed < f.at && seen.Changed%int64(time.Second) != 0
}

// clockMargin is how far the wall clock may fall behind the monotonic one
// during a walk. A change inside the margin counts as later than the floor.
const clockMargin = 10 * time.Millisecond

// TreeFloor is one change floor for everything below a folder. When each folder,
// observed after its listing was read, and each file settles, the listing is the
// tree as it was when the floor was taken. The zero value promises nothing.
type TreeFloor struct {
	floor ChangeFloor
	root  AllocationIdentity
	taken time.Time
}

// TakeTreeFloor takes the floor of the tree at path.
func TakeTreeFloor(path string) TreeFloor {
	folder, err := os.Open(path)
	if err != nil {
		return TreeFloor{}
	}
	defer func() { _ = folder.Close() }()
	info, err := folder.Stat()
	if err != nil || !info.IsDir() {
		return TreeFloor{}
	}
	out := TreeFloor{root: ObserveFile(info).Identity, taken: time.Now(), floor: FolderChangeFloor(folder)}
	out.floor.at -= int64(clockMargin)
	return out
}

// Settles reports whether an entry of the tree is as it was at the floor. An
// entry on another file system never settles: its clock made no promise here.
func (f TreeFloor) Settles(seen FileObservation) bool {
	return seen.Identity.Device == f.root.Device && f.floor.Settles(seen)
}

// SettlesRoot also requires that the folder is the one the floor was taken of.
func (f TreeFloor) SettlesRoot(seen FileObservation) bool {
	return seen.Identity == f.root && f.Settles(seen)
}

// ClockHeld reports whether the wall clock, which stamps changes, was not set
// back since the floor.
func (f TreeFloor) ClockHeld() bool { return clockHeld(f.taken, time.Now()) }

func clockHeld(taken, now time.Time) bool {
	return now.Round(0).Sub(taken.Round(0)) > now.Sub(taken)-clockMargin
}
