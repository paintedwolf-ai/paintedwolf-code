//go:build darwin && cgo

package descriptors

// RecursiveWatch reports that one registration observes a whole tree. The FSEvents
// stream on a root delivers every write beneath it, so coverage is complete
// the moment the root stream starts.
const RecursiveWatch = true

// WatchEntryDescriptors reports whether registrations charge for directory children.
const WatchEntryDescriptors = false

// DirectoryCost reports the logical cost of one directory under the recursive native
// FSEvents stream. The stream uses no descriptor per file or directory.
func DirectoryCost(int) int { return 1 }
