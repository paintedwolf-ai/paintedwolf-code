//go:build !darwin && !linux

package fseffect

// Each commit flushes its own text and folder here.
func syncFolderNow(int) (bool, error) { return true, nil }

func flushText(int) error { return nil }

type folderBatch struct{}

func (*folderBatch) handOver(int) (bool, error) { return true, nil }

func (*folderBatch) flush() error { return nil }
