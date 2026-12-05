//go:build linux && race

package docext

// Instrumented -race builds add the pre-parse VmData baseline so TSan's
// private runtime mappings do not exhaust the parser's RLIMIT_DATA budget.
func workerDataBaselineBytes() uint64 { return currentProcessDataBytes() }
