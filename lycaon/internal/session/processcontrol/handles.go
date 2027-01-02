package processcontrol

import (
	"github.com/lycaon/lycaon/internal/bgprocess"
)

// HandleState reports whether a background handle is known and still runs.
func (m *Service) HandleState(sessionID, handle string) (known, running bool) {
	if m == nil {
		return false, false
	}
	if known, running = m.Background.State(sessionID, handle); known {
		return known, running
	}
	_, complete := m.Report(sessionID, handle)
	return complete, false
}

// HandleSubject returns the command line behind a handle.
func (m *Service) HandleSubject(sessionID, handle string) string {
	if m == nil || m.Background == nil {
		return ""
	}
	command, err := m.Background.CommandLine(sessionID, handle)
	if err != nil {
		return ""
	}
	return command
}

// HandlesRunning reports whether a listed handle still runs or awaits report publication.
func (m *Service) HandlesRunning(sessionID string, handles []string) bool {
	if m == nil {
		return false
	}
	if m.Background.HasRunningHandles(sessionID, handles) {
		return true
	}
	for _, h := range bgprocess.DeliverableFinishedHandles(m.Background, sessionID, handles) {
		if _, published := m.Report(sessionID, h); !published {
			return true
		}
	}
	return false
}
