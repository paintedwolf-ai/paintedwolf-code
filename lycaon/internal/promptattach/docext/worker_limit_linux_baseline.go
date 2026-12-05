//go:build linux && !race

package docext

// Ordinary builds preserve the exact configured RLIMIT_DATA ceiling without
// adding pre-parse VmData.
func workerDataBaselineBytes() uint64 { return 0 }
