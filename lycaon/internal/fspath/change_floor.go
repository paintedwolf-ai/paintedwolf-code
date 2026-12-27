package fspath

import "time"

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
