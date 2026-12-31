package enginepaths

// WorkerMetadata identifies a direct child of a worker's private metadata directory.
type WorkerMetadata uint8

const (
	WorkerRecord WorkerMetadata = iota
	WorkerBacking
	WorkerView
	WorkerLastUse
	WorkerPristine
	WorkerStatManifest
	WorkerGit
	WorkerReadCache
	WorkerSourceSnapshot
	WorkerRemoving
	WorkerLentModes
)

// WorkerCapture identifies which part of a backup owns a worker record.
type WorkerCapture uint8

const (
	WorkerTransient WorkerCapture = iota
	WorkerPinned
	WorkerWithTree
)

var workerMetadata = [...]struct {
	name    string
	dir     bool
	capture WorkerCapture
}{
	WorkerRecord:         {"state.json", false, WorkerPinned},
	WorkerBacking:        {"backing", true, WorkerTransient},
	WorkerView:           {"view-metadata.json", false, WorkerTransient},
	WorkerLastUse:        {"LAST_USED", false, WorkerTransient},
	WorkerPristine:       {"pristine", true, WorkerWithTree},
	WorkerStatManifest:   {"stat-manifest", false, WorkerWithTree},
	WorkerGit:            {"materialized-git.json", false, WorkerPinned},
	WorkerReadCache:      {"read", true, WorkerTransient},
	WorkerSourceSnapshot: {"source-snapshot.json", false, WorkerTransient},
	WorkerRemoving:       {"removing", true, WorkerTransient},
	WorkerLentModes:      {"lent-modes", false, WorkerTransient},
}

func (part WorkerMetadata) Name() string { return workerMetadata[part].name }

// WorkerMetadataAt recognizes only the kind the writer creates at that address.
func WorkerMetadataAt(name string, directory bool) (WorkerMetadata, bool) {
	for i, part := range workerMetadata {
		if part.name == name && part.dir == directory {
			return WorkerMetadata(i), true
		}
	}
	return 0, false
}

func (part WorkerMetadata) Capture() WorkerCapture { return workerMetadata[part].capture }

// CopyRecords lists the records needed to derive an unpublished copy's changes.
func CopyRecords(yield func(WorkerMetadata, bool) bool) {
	for i, part := range workerMetadata {
		if part.capture != WorkerTransient && !yield(WorkerMetadata(i), part.dir) {
			return
		}
	}
}
