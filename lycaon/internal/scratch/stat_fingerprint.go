package scratch

import "os"

// StatFingerprint captures the metadata identity of a verified read-only file,
// including inode, size, mode, mtime, and ctime so in-place tampers that
// preserve mtime and size still invalidate the cache.
type StatFingerprint struct {
	Dev       uint64
	Ino       uint64
	Size      int64
	Mode      os.FileMode
	MtimeSec  int64
	MtimeNsec int64
	CtimeSec  int64
	CtimeNsec int64
}
