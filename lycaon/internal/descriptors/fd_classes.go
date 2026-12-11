package descriptors

import "strings"

// FDClass is a fixed, bounded, privacy-safe classification of an open OS file
// descriptor. It never retains filenames, paths, socket endpoints, addresses,
// or secret contents.
type FDClass uint8

const (
	FDClassFile FDClass = iota
	FDClassSocket
	FDClassPipe
	FDClassAnonInodeEventpoll
	FDClassAnonInodePidfd
	FDClassAnonInodeInotify
	FDClassAnonInodeOther
	FDClassOther
	fdClassCount
)

var fdClassNames = [fdClassCount]string{
	FDClassFile:               "file",
	FDClassSocket:             "socket",
	FDClassPipe:               "pipe",
	FDClassAnonInodeEventpoll: "anon_inode_eventpoll",
	FDClassAnonInodePidfd:     "anon_inode_pidfd",
	FDClassAnonInodeInotify:   "anon_inode_inotify",
	FDClassAnonInodeOther:     "anon_inode_other",
	FDClassOther:              "other",
}

// String returns the fixed bounded class name.
func (c FDClass) String() string {
	if int(c) < len(fdClassNames) {
		return fdClassNames[c]
	}
	return "other"
}

// FDClassNames returns the fixed ordered list of bounded FD class names.
func FDClassNames() []string {
	out := make([]string, len(fdClassNames))
	copy(out, fdClassNames[:])
	return out
}

// ClassifyFDTarget maps a Linux /proc/self/fd readlink target into one of the
// fixed bounded FD classes without retaining any path, endpoint, or content.
func ClassifyFDTarget(target string) FDClass {
	switch {
	case strings.HasPrefix(target, "socket:"):
		return FDClassSocket
	case strings.HasPrefix(target, "pipe:"):
		return FDClassPipe
	case target == "anon_inode:[eventpoll]":
		return FDClassAnonInodeEventpoll
	case target == "anon_inode:[pidfd]":
		return FDClassAnonInodePidfd
	case target == "anon_inode:inotify" || target == "anon_inode:[inotify]":
		return FDClassAnonInodeInotify
	case strings.HasPrefix(target, "anon_inode:"):
		return FDClassAnonInodeOther
	case strings.HasPrefix(target, "/"):
		return FDClassFile
	default:
		return FDClassOther
	}
}
