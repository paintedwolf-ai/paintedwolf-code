//go:build (darwin && !cgo) || dragonfly || freebsd || netbsd || openbsd

package descriptors

// RecursiveWatch is false: kqueue observes one directory per registration, so a
// tree is covered only as far as the budget registered it.
const RecursiveWatch = false

// WatchEntryDescriptors reports whether registrations charge for directory children.
const WatchEntryDescriptors = true

// DirectoryCost reports the descriptors fsnotify spends registering one directory:
// kqueue watches descriptors, so fsnotify opens the directory and every entry
// in it. The directory is also counted in its parent's entry list, so the
// total overcounts by one per directory.
func DirectoryCost(entries int) int { return entries + 1 }
