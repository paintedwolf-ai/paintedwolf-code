package backup

import (
	"path/filepath"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/sourceblob"
)

// retainCapture keeps the folders and the stored bodies that a capture reads.
func retainCapture(dataDir string) func() {
	folders := bloblifecycle.Folders(dataDir)
	folders.RLock()
	sourceRelease := sourceblob.New(filepath.Join(dataDir, enginepaths.SourceContentDirName)).AcquireReferenceLease()
	contentRelease := bloblifecycle.AcquirePublication(dataDir)
	return func() { contentRelease(); sourceRelease(); folders.RUnlock() }
}
