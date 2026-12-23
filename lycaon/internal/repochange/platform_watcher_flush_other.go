//go:build !linux && (!darwin || !cgo)

package repochange

// PlatformBarrierOrdered is false because these fsnotify backends give no FIFO
// proof that a sentinel follows earlier writes, so Flush fails closed to
// SettleUnproven.
const PlatformBarrierOrdered = false
