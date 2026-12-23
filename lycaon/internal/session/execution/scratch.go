package execution

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/pkg/api"
)

// PromptScratchDir describes the scratch capability without allocating folders
// for a prospective Home chat. Its portable name is stable across sessions.
func (m *Lifetime) PromptScratchDir(ctx context.Context, sess *api.Session) string {
	if m == nil || m.scratch == nil || sess == nil {
		return ""
	}
	if sess.ID == "" {
		return projectroot.ScratchAddress("")
	}
	dirs, _ := m.SessionDirectories(ctx, sess)
	return dirs.Scratch
}

// SessionDirectories prepares the writable scratch and host-owned output
// capabilities before the iteration can launch a command.
func (m *Lifetime) SessionDirectories(ctx context.Context, sess *api.Session) (scratch.Directories, error) {
	if m == nil || m.scratch == nil || sess == nil {
		return scratch.Directories{}, nil
	}
	name, err := m.scratch.SessionName(ctx, sess.ID)
	if err != nil {
		return scratch.Directories{}, err
	}
	dirs, err := m.scratch.Ensure(name)
	if err != nil {
		return scratch.Directories{}, fmt.Errorf("prepare session folders: %w", err)
	}
	return dirs, nil
}

// ExistingSessionOutputDir returns the existing output directory for sessionID
// without creating scratch or output folders.
func (m *Lifetime) ExistingSessionOutputDir(ctx context.Context, sessionID string) (string, bool, error) {
	if m == nil || m.scratch == nil {
		return "", false, fmt.Errorf("session scratch folders unavailable")
	}
	return m.scratch.ExistingOutputDir(ctx, sessionID)
}

func (m *Lifetime) ExistingSessionScratchExportDirs(ctx context.Context, sessionID string) (string, string, bool, error) {
	if m == nil || m.scratch == nil {
		return "", "", false, fmt.Errorf("session scratch folders unavailable")
	}
	return m.scratch.ExistingScratchExportDirs(ctx, sessionID)
}

// ReclaimScratch clears every idle session's scratch. A session with a turn in
// flight or a live process keeps its folder: both can still be writing to it.
func (m *Lifetime) ReclaimScratch(ctx context.Context) error {
	if m == nil || m.scratch == nil {
		return nil
	}
	var lookupErrors []error
	_, err := m.scratch.Reclaim(ctx, func(name string) (func(), bool) {
		id, found, err := m.scratch.SessionFor(ctx, name)
		if errors.Is(err, scratch.ErrMigrationPending) {
			return nil, false
		}
		if err != nil {
			lookupErrors = append(lookupErrors, err)
			return nil, false
		}
		if found {
			return m.holdIdleScratch(id)
		}
		legacy, err := m.scratch.IsLegacySessionName(ctx, name)
		if err != nil {
			lookupErrors = append(lookupErrors, err)
			return nil, false
		}
		return func() {}, !legacy
	})
	return errors.Join(append(lookupErrors, err)...)
}

// holdIdleScratch claims a session's turn lock so no turn starts while its
// scratch is removed, and passes over a session with a live process.
func (m *Lifetime) holdIdleScratch(sessionID string) (func(), bool) {
	unlock, ok := m.TryIdleMutation(sessionID)
	if !ok {
		return nil, false
	}
	if m.processes != nil && m.processes.HasRunning(sessionID) {
		unlock()
		return nil, false
	}
	return unlock, true
}
