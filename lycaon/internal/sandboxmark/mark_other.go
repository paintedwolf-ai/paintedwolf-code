//go:build !darwin

package sandboxmark

import "github.com/lycaon/lycaon/internal/osprocess"

// Enable creates nothing: only macOS needs a sandbox to find a command's
// detached descendants.
func Enable() (string, error) { return "", nil }

// Processes finds nothing without a mark.
func Processes(string) []osprocess.Incarnation { return nil }

// NewLaunch needs no marker on systems with native launch ownership.
func NewLaunch() (Launch, error) { return Launch{}, nil }

// Settle has no marker work on this platform.
func (Launch) Settle() error { return nil }

// AuditTokenMatchesOwner reports false on platforms without Seatbelt launch marks.
func AuditTokenMatchesOwner([8]uint32, Owner) bool { return false }

// ListeningUnixSockets returns nil on platforms without Seatbelt launch marks.
func ListeningUnixSockets(owner Owner) []string {
	_ = LiveMarks(owner)
	return nil
}
