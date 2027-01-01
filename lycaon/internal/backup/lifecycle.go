package backup

import (
	"path/filepath"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/sourceblob"
)

// retainCapture keeps the folders and the stored bodies that a capture reads.
func retainCapture(dataDir string) func() {
	folders := retainFolders(dataDir)
	bodies := retainBodies(dataDir)
	return func() { bodies(); folders() }
}

func retainFolders(dataDir string) func() {
	folders := &bloblifecycle.ForDevice(dataDir).Folders
	folders.RLock()
	return folders.RUnlock
}

func retainBodies(dataDir string) func() {
	sourceRelease := sourceblob.New(filepath.Join(dataDir, enginepaths.SourceContentDirName)).AcquireReferenceLease()
	contentRelease := bloblifecycle.AcquirePublication(dataDir)
	return func() { contentRelease(); sourceRelease() }
}
