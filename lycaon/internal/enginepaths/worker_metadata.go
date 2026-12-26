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
)

var workerMetadata = [...]struct {
	name string
	dir  bool
}{
	WorkerRecord:         {"state.json", false},
	WorkerBacking:        {"backing", true},
	WorkerView:           {"view-metadata.json", false},
	WorkerLastUse:        {"LAST_USED", false},
	WorkerPristine:       {"pristine", true},
	WorkerStatManifest:   {"stat-manifest", false},
	WorkerGit:            {"materialized-git.json", false},
	WorkerReadCache:      {"read", true},
	WorkerSourceSnapshot: {"source-snapshot.json", false},
	WorkerRemoving:       {"removing", true},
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
