//go:build !darwin

package sandboxmark

import "github.com/lycaon/lycaon/internal/osprocess"

// Enable creates nothing: only macOS needs a sandbox to find a command's
// detached descendants.
func Enable() (string, error) { return "", nil }

// Processes finds nothing without a mark.
func Processes(string) ([]osprocess.Incarnation, error) { return nil, nil }

// NewLaunch needs no marker on systems with native launch ownership.
func NewLaunch() (Launch, error) { return Launch{}, nil }

// Settle has no marker work on this platform.
func (Launch) Settle() (int, error) { return 0, nil }

// RegisterLaunch is a no-op on platforms without Seatbelt launch marks.
func RegisterLaunch(Owner, Launch) {}

// UnregisterLaunch is a no-op on platforms without Seatbelt launch marks.
func UnregisterLaunch(Launch) {}

func unregisterMarkDir(string) {}
