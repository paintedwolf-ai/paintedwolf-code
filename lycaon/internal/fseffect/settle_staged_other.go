//go:build !darwin && !linux

package fseffect

// KeepStagedNotes does nothing: this platform has no settlement.
func KeepStagedNotes(string, string, ...string) (func() error, error) {
	return func() error { return nil }, nil
}

// SettleStaged finds nothing, because no notes are kept.
func SettleStaged(string) ([]KeptFile, error) { return nil, nil }
