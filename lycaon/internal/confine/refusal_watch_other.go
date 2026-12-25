//go:build !linux && (!darwin || !cgo)

package confine

// newRefusalSource reports no source where no kernel adapter reports refusals.
func newRefusalSource(string, ProcessCustody) refusalSource { return nil }
