//go:build linux

package repochange

// PlatformBarrierOrdered is true because inotify queues sentinel events in
// strict FIFO order after earlier writes.
const PlatformBarrierOrdered = true
