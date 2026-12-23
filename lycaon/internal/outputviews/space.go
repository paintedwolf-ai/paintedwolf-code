package outputviews

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/tooloutput"
)

// Placement says where a view's file is. The row and the stored copy stay
// through every placement.
type Placement string

// Placements of a view's file.
const (
	// PlacementPending marks a bound view whose file was not written yet.
	PlacementPending Placement = "pending"
	// PlacementPresent marks a file that lies in @output and takes up room.
	PlacementPresent Placement = "present"
	// PlacementMadeWay marks a file removed to make room; a read brings it back.
	PlacementMadeWay Placement = "made_way"
)

// sessionSpace accounts for one session's @output: the files of ended results
// and jobs are rows, the files of running jobs are reservations here. Its lock
// covers every change to either.
type sessionSpace struct {
	mu      sync.Mutex
	users   int
	running map[string]int64
	// holds counts programs for which every file must stay.
	holds int
}

func (s *sessionSpace) runningBytes(except string) int64 {
	var total int64
	for hostID, bytes := range s.running {
		if hostID != except {
			total += bytes
		}
	}
	return total
}

func (m *Manager) lockSpace(sessionID string) (*sessionSpace, func()) {
	m.spaceMu.Lock()
	space := m.spaces[sessionID]
	if space == nil {
		space = &sessionSpace{running: map[string]int64{}}
		m.spaces[sessionID] = space
	}
	space.users++
	m.spaceMu.Unlock()

	space.mu.Lock()
	return space, func() {
		idle := len(space.running) == 0 && space.holds == 0
		space.mu.Unlock()
		m.spaceMu.Lock()
		space.users--
		if space.users == 0 && idle && m.spaces[sessionID] == space {
			delete(m.spaces, sessionID)
		}
		m.spaceMu.Unlock()
	}
}

// runningLimit leaves room for the largest result, so running jobs can never
// keep a result from its file.
func (m *Manager) runningLimit() int64 {
	return m.maxSessionBytes - min(tooloutput.DefaultMaxSpillFileBytes, m.maxSessionBytes/2)
}

// makeRoomLocked removes the files placed longest ago until need more bytes
// fit. The file of hostID, which is about to be replaced, does not count.
func (m *Manager) makeRoomLocked(ctx context.Context, space *sessionSpace, sessionID, outputDir, hostID string, need int64) error {
	if need+space.runningBytes("") > m.maxSessionBytes {
		return fmt.Errorf("%w: %d bytes beside %d of running jobs exceed %d", ErrQuotaExceeded, need, space.runningBytes(""), m.maxSessionBytes)
	}
	if space.holds > 0 {
		return nil
	}
	present, err := m.listViews(ctx, `session_id = ? AND placement = 'present' AND host_id <> ? ORDER BY placed_at, host_id`, sessionID, hostID)
	if err != nil {
		return err
	}
	used := need + space.runningBytes("")
	for _, view := range present {
		used += view.RetainedBytes
	}
	var stuck error
	for _, view := range present {
		if used <= m.maxSessionBytes {
			return nil
		}
		if err := m.removeTamperedDerived(view, outputDir); err != nil {
			stuck = errors.Join(stuck, err)
			continue
		}
		if err := m.setPlacement(ctx, view, PlacementMadeWay); err != nil {
			return err
		}
		used -= view.RetainedBytes
	}
	if used <= m.maxSessionBytes {
		return nil
	}
	return errors.Join(ErrQuotaExceeded, stuck)
}

// setPlacement records where view's file is now.
func (m *Manager) setPlacement(ctx context.Context, view View, placement Placement) error {
	res, err := m.database.ExecContext(ctx, `UPDATE session_output_views SET placement = ?, placed_at = ? WHERE host_id = ? AND session_id = ?`,
		placement, placementTime(), view.HostID, view.SessionID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return ErrOutputViewNotFound
	}
	return nil
}

// placementTime sorts as text in the order of time.
func placementTime() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")
}

// placeLocked writes view's file from its stored copy, after making room.
func (m *Manager) placeLocked(ctx context.Context, space *sessionSpace, view View, outputDir string) error {
	if err := m.makeRoomLocked(ctx, space, view.SessionID, outputDir, view.HostID, view.RetainedBytes); err != nil {
		return err
	}
	if err := m.materializeViewLocked(ctx, view, outputDir); err != nil {
		return err
	}
	err := m.setPlacement(ctx, view, PlacementPresent)
	if errors.Is(err, ErrOutputViewNotFound) {
		// The session was deleted meanwhile; no row owns the file.
		return errors.Join(err, m.removeTamperedDerived(view, outputDir))
	}
	return err
}

// HoldSessionFiles brings back every file of the session and keeps them all
// until release, whatever their size. The error names the first file whose
// stored copy is gone; the other files are in place even then.
func (m *Manager) HoldSessionFiles(ctx context.Context, sessionID, outputDir string) (release func(), err error) {
	if m == nil || m.database == nil || sessionID == "" || outputDir == "" {
		return func() {}, nil
	}
	space, unlock := m.lockSpace(sessionID)
	space.holds++
	unlock()
	var once sync.Once
	release = func() {
		once.Do(func() { m.releaseHold(context.WithoutCancel(ctx), sessionID, outputDir) })
	}
	views, err := m.listViews(ctx, `session_id = ? ORDER BY host_id`, sessionID)
	if err != nil {
		return release, err
	}
	var lost error
	for _, view := range views {
		if err := ctx.Err(); err != nil {
			return release, err
		}
		err := m.presentView(ctx, sessionID, outputDir, view.RelPath, false)
		var gone *LostOutputError
		switch {
		case err == nil, errors.Is(err, ErrOutputViewNotFound), errors.Is(err, errReachWithdrawn):
		case errors.As(err, &gone) && fileAbsent(view, outputDir):
			if lost == nil {
				lost = err
			}
		default:
			return release, err
		}
	}
	if repairer := m.commandRepairer(); repairer != nil {
		if err := repairer.EnsureCommandOutputViews(ctx, sessionID, outputDir); err != nil {
			return release, err
		}
	}
	return release, lost
}

func (m *Manager) releaseHold(ctx context.Context, sessionID, outputDir string) {
	space, unlock := m.lockSpace(sessionID)
	defer unlock()
	space.holds--
	if space.holds > 0 {
		return
	}
	if err := m.makeRoomLocked(ctx, space, sessionID, outputDir, "", 0); err != nil {
		slog.WarnContext(ctx, "session output stays above its limit", "session_id", sessionID, "error", err)
	}
}

// ReserveLive grants a running job up to want bytes for its files. The files
// of other running jobs never make way for it.
func (m *Manager) ReserveLive(ctx context.Context, sessionID, hostID, outputDir string, want int64) (int64, error) {
	space, unlock := m.lockSpace(sessionID)
	defer unlock()
	grant := max(0, min(want, m.runningLimit()-space.runningBytes(hostID)))
	previous, had := space.running[hostID]
	space.running[hostID] = grant
	if err := m.makeRoomLocked(ctx, space, sessionID, outputDir, "", 0); err != nil {
		space.running[hostID] = previous
		if !had {
			delete(space.running, hostID)
		}
		return 0, err
	}
	return grant, nil
}

// SettleLive records the room a running job's files need after a write.
func (m *Manager) SettleLive(sessionID, hostID string, held int64) {
	space, unlock := m.lockSpace(sessionID)
	defer unlock()
	if held <= 0 {
		delete(space.running, hostID)
		return
	}
	space.running[hostID] = held
}
