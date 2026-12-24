//go:build !darwin && !linux

package fseffect

// KeepStagedNotes does nothing: this platform has no settlement.
func KeepStagedNotes(string, string) error { return nil }

// SettleStaged finds nothing, because no notes are kept.
func SettleStaged(string) ([]KeptFile, error) { return nil, nil }
