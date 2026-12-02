package descriptors

import (
	"errors"
	"log/slog"
	"syscall"
	"time"
)

type Limit uint8

const (
	NoLimit Limit = iota
	ProcessLimit
	SystemLimit
)

func Classify(err error) Limit {
	switch {
	case errors.Is(err, syscall.EMFILE):
		return ProcessLimit
	case errors.Is(err, syscall.ENFILE):
		return SystemLimit
	default:
		return platformLimit(err)
	}
}

// NoteError latches real open failures independently of logical reservations.
func (c *Controller) NoteError(err error) Limit {
	kind := Classify(err)
	if kind != NoLimit {
		c.mu.Lock()
		if c.state.Cause == NoLimit {
			c.next = time.Time{}
			c.refreshLocked()
			if !c.state.Pressure {
				slog.Warn("engine open refused by operating system", "kind", kind, "reserved", c.state.Reserved)
			}
		}
		c.state.Pressure = true
		if c.state.Cause != SystemLimit {
			c.state.Cause = kind
		}
		c.clearSamples = 0
		c.mu.Unlock()
	}
	return kind
}

// NoteSuccessfulOpen confirms a real service operation could obtain a handle.
// Low process counts alone cannot demonstrate recovery from a system-wide limit.
func (c *Controller) NoteSuccessfulOpen() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refreshLocked()
	if c.state.Cause == SystemLimit && c.clearSamples >= 2 {
		c.state.Cause = NoLimit
		c.state.Pressure = false
	}
}
