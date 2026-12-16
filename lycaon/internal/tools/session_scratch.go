package tools

import "errors"

// ErrSessionScratchUnavailable marks an @scratch path with no folder to resolve against.
var ErrSessionScratchUnavailable = errors.New("session scratch is unavailable")
