//go:build !darwin && !dragonfly && !freebsd && !netbsd && !openbsd

package descriptors

// RecursiveWatch is false: inotify and ReadDirectoryChangesW as fsnotify drives
// them report on one directory per registration.
const RecursiveWatch = false

// WatchEntryDescriptors reports whether registrations charge for directory children.
const WatchEntryDescriptors = false

// DirectoryCost reports what fsnotify spends registering one directory. inotify and
// ReadDirectoryChangesW watch the directory itself, so a directory costs one
// registration however many entries it holds.
func DirectoryCost(int) int { return 1 }
