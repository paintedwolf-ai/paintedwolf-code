package declindex

import "time"

// measuredFileSystems lists the file systems on which a change floor holds,
// with what was observed there. A row on any other file system never settles:
// its digest is compared on every lookup that needs it.
var measuredFileSystems = map[string]string{
	"ext4":  "Linux 7.0: the first store through each new mapping moves ctime; a write after ctime passed the coarse clock always moves it",
	"tmpfs": "Linux 7.0: as ext4",
	"apfs":  "Darwin 27.2: a write always moves ctime; mapped stores move it when flushed or unmapped",
}

func measuredFileSystem(name string) bool { return measuredFileSystems[name] != "" }

// settledBy reports whether every change after a read must move the file's
// ctime away from stamp, so that an unchanged revision key proves unchanged
// bytes. floor is the change floor taken before the stamp and the read.
//
// A ctime without a fraction of a second may come from a file system that
// rounds it, where a later change can round to the same value.
func settledBy(stamp FileStamp, floor int64, known bool) bool {
	return known && stamp.Changed > 0 && stamp.Changed < floor && stamp.Changed%int64(time.Second) != 0
}
