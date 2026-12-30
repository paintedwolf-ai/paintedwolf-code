//go:build !linux && !darwin

package checkpoint

import "os"

func managedFolder(os.FileInfo) bool                                  { return false }
func openRecordedTarget(*targetRoot, targetUndo) (*targetUndo, error) { return nil, ErrInvalidManifest }
