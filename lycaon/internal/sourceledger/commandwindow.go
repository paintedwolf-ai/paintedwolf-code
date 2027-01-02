package sourceledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	// commandWindowSettle allows trailing watcher events.
	commandWindowSettle = 2 * time.Second
	// windowFinalPassAllowance covers the final inventory pass that runs after
	// commandWindowSettle, including its watcher quiet waits.
	windowFinalPassAllowance = 4 * time.Second
	// WindowSettleBudget bounds how long a read of the session's work waits for
	// its closing windows: the settle wait plus the final pass. A window still
	// settling after that is reported, not awaited.
	WindowSettleBudget = commandWindowSettle + windowFinalPassAllowance
)

// CommandWindowInput opens one host-run command's observation window.
type CommandWindowInput struct {
	ProjectID string
	Roots     []RootSpec
	// OutsideOnly opens a window that observes only Outside roots without
	// anchoring or claiming attached project roots (used for isolated workers
	// whose overlay writes settle through promotion).
	OutsideOnly    bool
	SessionID      string
	JobID          string
	SessionScratch string
	Turn           int
	ToolCallID     string
	ToolName       string
	CommandLine    string
	// Outside are the command's write roots beyond the project.
	Outside []OutsideRootSpec
}

type CommandWindow struct {
	ID            string
	ProjectID     string
	SessionID     string
	Turn          int
	ToolCallID    string
	ToolName      string
	CommandLine   string
	State         api.SourceCommandWindowState
	AdmissionMode string
	Ordinal       int64
	StartedTS     time.Time
	EndedTS       time.Time
	Coverage      []FolderCoverage
}

type CommandWindowOpener interface {
	OpenCommandWindow(context.Context, CommandWindowInput) (*OpenCommandWindow, error)
	PlaceScratch(ctx context.Context, projectID, sessionID, dir string) error
}

type OpenCommandWindow struct {
	ID string

	store  *Commands
	window *openCommandWindow
	closed sync.Once
	opener sync.Once
}

type openCommandWindow struct {
	id             string
	projectID      string
	roots          []RootSpec
	outsideOnly    bool
	sessionID      string
	jobID          string
	sessionScratch string
	turn           int
	toolCallID     string
	toolName       string
	ordinal        int64
	started        time.Time
	// interrupted means the app stopped during the window, so what differs now
	// may be anybody's change.
	interrupted bool
	// startSnapshotID anchors subsequent changes. It moves when the window
	// re-anchors and when a pass settles drift the window did not claim.
	startSnapshotID string
	// settled closes once settlement has finished, successfully or not.
	settled chan struct{}
	outside *outsideObservation
	// retained is what the window's before-images hold across all its folders.
	retained *retainedSet

	// receiptMu orders publication of an unresolved ID against terminal pruning.
	receiptMu        sync.Mutex
	receiptRequested bool
	receiptPruned    bool

	mu           sync.Mutex
	startChecked bool
	startMissing bool
	start        sourcesnapshot.Snapshot
	// recordedGone are the deletions since start that are in history already. A
	// created or changed file has a head that says so; a deleted one has none.
	recordedGone  map[string]struct{}
	admissionMode string
	// attachedBoundaries are what the window's start or its last claiming pass
	// did not observe.
	attachedBoundaries []sourcesnapshot.Boundary
	// noBaseline means nothing tells the window's changes from what was there
	// before: a process ran unwatched, or the start can no longer be read.
	noBaseline bool
	// coverage is the attached roots' coverage once settlement decides it.
	coverage []FolderCoverage
	windowClaim
}

// windowClaim is what a window may claim of the drift that a pass observes. It
// is guarded by Commands.windowsMu, because windows divide the drift among them.
type windowClaim struct {
	// Exited windows attribute trailing changes but yield to running commands.
	closing bool
	// active is whether the window may claim drift: a hold is live, or the last
	// one ended and its settle grace has not finished.
	active bool
	holds  int
	// anchoring is non-nil while the window re-anchors.
	anchoring *windowAnchor
	// quiet is non-nil during a settle grace, and closes when a hold or the
	// close ends that grace early.
	quiet chan struct{}
	// incomplete means a final pass failed. The window claims nothing, and the
	// next completed pass records the same drift as outside changes.
	incomplete bool
	finalized  bool
}

// entryKey addresses one file across snapshot entries and branch heads.
func entryKey(rootID, path string) string {
	return rootID + "\x00" + path
}

// startSnapshot returns the generation the window opened on. A start the
// store no longer holds excludes untracked files from admission, so the window
// has not observed its folders.
func (w *openCommandWindow) startSnapshot(ctx context.Context, snapshots *sourcesnapshot.Store) (sourcesnapshot.Snapshot, bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.startChecked {
		start, err := snapshots.Get(ctx, w.startSnapshotID)
		if ctx.Err() != nil {
			return sourcesnapshot.Snapshot{}, false, ctx.Err()
		}
		w.start, w.startChecked, w.startMissing = start, true, err != nil
		if err != nil {
			w.noBaseline = true
			slog.WarnContext(ctx, "command window start snapshot unavailable; untracked files stay out of history",
				"window_id", w.id, "snapshot_id", w.startSnapshotID, "err", err)
		}
	}
	return w.start, !w.startMissing, nil
}

// moveStart re-bases the window, so later admissions begin at snapshotID.
func (w *openCommandWindow) moveStart(snapshotID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.startSnapshotID != snapshotID {
		w.startSnapshotID, w.startChecked, w.recordedGone = snapshotID, false, nil
	}
}

// noteRecorded keeps the deletions in admitted from being recorded again while
// the window's start stays.
func (w *openCommandWindow) noteRecorded(admitted []RecordInput) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, in := range admitted {
		if in.Op != api.SourceChangeOpDelete {
			continue
		}
		if w.recordedGone == nil {
			w.recordedGone = make(map[string]struct{})
		}
		w.recordedGone[entryKey(in.RootID, in.Path)] = struct{}{}
	}
}

func (w *openCommandWindow) hasRecordedGone(key string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, recorded := w.recordedGone[key]
	return recorded
}

func (w *openCommandWindow) currentStart() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.startSnapshotID
}

// OpenCommandWindow reconciles the tree, remembers that inventory as the
// window's start, and records the window on the project's source clock. It
// opens active, held by its opener until ReleaseOpener or Close.
func (s *Commands) OpenCommandWindow(ctx context.Context, in CommandWindowInput) (*OpenCommandWindow, error) {
	if s == nil || s.sqlDB == nil {
		return nil, fmt.Errorf("ledger not configured")
	}
	in.ProjectID = strings.TrimSpace(in.ProjectID)
	in.ToolName = strings.TrimSpace(in.ToolName)
	if in.OutsideOnly {
		if in.ProjectID == "" || in.ToolName == "" || len(in.Roots) != 0 || len(in.Outside) == 0 {
			return nil, fmt.Errorf("outside-only command window requires project, tool name, outside roots, and no attached roots")
		}
	} else if in.ProjectID == "" || in.ToolName == "" || len(in.Roots) == 0 {
		return nil, fmt.Errorf("command window requires project, tool name, and roots")
	}
	// Recovery interrupts every running row, so no row may be written before it
	// has succeeded: a later retry would end a live window.
	if err := s.RecoverInterruptedWindows(ctx); err != nil {
		return nil, err
	}
	var snapshotID string
	if !in.OutsideOnly {
		var err error
		snapshotID, err = s.anchorStart(ctx, in.ProjectID, in.Roots)
		if err != nil {
			return nil, err
		}
	}
	outsideID, err := s.outsideNamespace(ctx, in.ProjectID)
	if err != nil {
		return nil, err
	}
	window := &openCommandWindow{
		outside: &outsideObservation{rootID: outsideID, joins: make(chan struct{}, 1)}, retained: newRetainedSet(),
		id: newID(), projectID: in.ProjectID,
		roots: append([]RootSpec(nil), in.Roots...), outsideOnly: in.OutsideOnly,
		sessionID:      strings.TrimSpace(in.SessionID),
		jobID:          strings.TrimSpace(in.JobID),
		sessionScratch: strings.TrimSpace(in.SessionScratch),
		turn:           in.Turn, toolCallID: strings.TrimSpace(in.ToolCallID), toolName: in.ToolName,
		started:         time.Now().UTC(),
		startSnapshotID: snapshotID,
		settled:         make(chan struct{}),
		windowClaim:     windowClaim{active: true, holds: 1},
	}
	if err := s.insertWindow(ctx, window, in.CommandLine); err != nil {
		return nil, err
	}
	var starts []windowStart
	if snapshotID != "" {
		starts = append(starts, windowStart{snapshotID: snapshotID})
	}
	starts = append(starts, s.baselineOutside(ctx, window, in.Outside)...)
	if len(starts) > 0 {
		if err := s.retention.Retain(ctx, window, starts...); err != nil {
			// No window opens, so nothing else would end the row.
			return nil, errors.Join(err, s.finishWindow(context.WithoutCancel(ctx), window, "", nil, time.Now().UTC()))
		}
	}
	s.windowsMu.Lock()
	s.openWindows[in.ProjectID] = append(s.openWindows[in.ProjectID], window)
	s.windowsMu.Unlock()
	return &OpenCommandWindow{ID: window.id, store: s, window: window}, nil
}

// anchorStart reconciles the tree so drift from before this point is not
// attributed, and names the inventory that results; incomplete coverage cannot
// prove the tree unchanged, so it pays a pass.
func (s *Commands) anchorStart(ctx context.Context, projectID string, roots []RootSpec) (string, error) {
	req, err := s.boundaryRequest(ctx, projectID, roots)
	if err != nil {
		return "", err
	}
	if err := s.inventory.EnsureInventory(ctx, req); err != nil {
		return "", err
	}
	state, err := s.inventory.InventoryState(ctx, projectID, inventoryBranch(req.Roots), req.RootsGeneration)
	if err != nil {
		return "", err
	}
	return state.SnapshotID, nil
}

func (s *Commands) insertWindow(ctx context.Context, w *openCommandWindow, commandLine string) error {
	s.recordMu.Lock()
	defer s.recordMu.Unlock()
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	ordinal, err := q.AdvanceSourceOrdinal(ctx, w.projectID)
	if err != nil {
		return err
	}
	if err := q.InsertSourceCommandWindow(ctx, db.InsertSourceCommandWindowParams{
		ID: w.id, ProjectID: w.projectID,
		SessionID: w.sessionID, Turn: int64(w.turn), ToolCallID: w.toolCallID,
		ToolName: w.toolName, CommandLine: commandLine, Ordinal: ordinal,
		StartedTs: w.started.Format(time.RFC3339Nano),
	}); err != nil {
		return err
	}
	w.ordinal = ordinal
	return tx.Commit()
}

// ErrWindowClosed refuses a hold on a window whose program has settled.
var ErrWindowClosed = errors.New("command window is closed")

// windowInventoryRequest reads the project's current root generation so the
// window's passes join the same inventory lineage as the watcher's.
func (s *Commands) windowInventoryRequest(ctx context.Context, projectID string, roots []RootSpec) (InventoryRequest, error) {
	project, err := s.queries.GetProjectByID(ctx, projectID)
	if err != nil {
		return InventoryRequest{}, err
	}
	return InventoryRequest{
		ProjectID: projectID, RootsGeneration: int(project.RootsGeneration),
		Roots: append([]RootSpec(nil), roots...),
	}, nil
}

// boundaryRequest asks for the tree as it is now, for a window's start and end.
// A change that just landed moves the change token once the watcher flushes and
// its burst is delivered. Unless every root settles that way, the pass checks
// every file: remembered changes could miss the newest.
func (s *Commands) boundaryRequest(ctx context.Context, projectID string, roots []RootSpec) (InventoryRequest, error) {
	req, err := s.windowInventoryRequest(ctx, projectID, roots)
	if err != nil {
		return req, err
	}
	for _, root := range roots {
		if repochange.SettleRootStatus(ctx, root.Path, s.startQuietWait) != repochange.SettleQuiet {
			req.Force, req.Verify = true, sourcesnapshot.VerifyContent
			return req, nil
		}
	}
	req.Force = !sourcesnapshot.ChangeTokenTrusted(snapshotRoots(roots))
	return req, nil
}

// Close starts settlement after process exit. Without complete watcher coverage,
// it runs the final pass synchronously; Settled signals completion.
func (o *OpenCommandWindow) Close(ctx context.Context) error {
	if o == nil || o.store == nil {
		return nil
	}
	var err error
	o.closed.Do(func() { err = o.store.closeCommandWindow(ctx, o.window) })
	return err
}

// Ordinal is the window's place in the project's history: what was recorded
// while it is open comes after it.
func (o *OpenCommandWindow) Ordinal() int64 { return o.window.ordinal }

// Settled closes once settlement has finished, whether or not it succeeded.
func (o *OpenCommandWindow) Settled() <-chan struct{} {
	if o == nil || o.window == nil {
		closed := make(chan struct{})
		close(closed)
		return closed
	}
	return o.window.settled
}

// IsSettled reports, without waiting, whether settlement succeeded, so the
// window's record is complete.
func (o *OpenCommandWindow) IsSettled() bool {
	select {
	case <-o.Settled():
	default:
		return false
	}
	if o == nil || o.window == nil {
		return true
	}
	o.store.windowsMu.Lock()
	defer o.store.windowsMu.Unlock()
	return !o.window.incomplete
}

// ChangedFiles reports whether the window has recorded a changed file beyond the
// chat's scratch folder. Before settlement the record can still grow.
func (o *OpenCommandWindow) ChangedFiles(ctx context.Context) (changed bool, err error) {
	scratch, _ := projectroot.OutsideRel(fspath.CanonicalPath(o.window.sessionScratch))
	err = o.store.sqlDB.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM source_operations o JOIN source_effects e ON e.operation_id = o.id
		WHERE o.command_window_id = ?1 AND NOT (e.root_id = ?2 AND ?3 != '' AND (e.path = ?3 OR substr(e.path, 1, length(?3) + 1) = ?3 || '/'))
	)`, o.ID, o.window.outside.rootID, scratch).Scan(&changed)
	return changed, err
}

// ScratchChanged reports whether the source history holds a change below dir, the
// scratch folder of sessionID. Program temporary files never enter the history.
func (s *Commands) ScratchChanged(ctx context.Context, sessionID, dir string) (changed bool, err error) {
	rel, ok := projectroot.OutsideRel(fspath.CanonicalPath(dir))
	if !ok {
		return false, fmt.Errorf("scratch folder of session %s has no recorded place", sessionID)
	}
	// A worker's outside files are listed with its chat.
	chat, err := s.queries.GetRootSessionID(ctx, sessionID)
	if err != nil {
		return false, err
	}
	err = s.sqlDB.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM source_chat_files c JOIN source_effects e ON e.file_id = c.file_id
		WHERE c.session_id = ?1 AND c.changed = 1 AND substr(e.path, 1, length(?2) + 1) = ?2 || '/'
	)`, chat, rel).Scan(&changed)
	return changed, err
}

// PrepareReceipt reports whether the terminal coverage can be embedded directly.
// An unresolved ID is kept through settlement until recovery checks the transcript.
func (o *OpenCommandWindow) PrepareReceipt() bool {
	if o == nil || o.window == nil {
		return true
	}
	w := o.window
	w.receiptMu.Lock()
	defer w.receiptMu.Unlock()
	if w.receiptPruned || o.IsSettled() {
		return true
	}
	w.receiptRequested = true
	return false
}

// SessionWindow is one of a session's windows that has not settled.
type SessionWindow struct {
	ID string
	// Active windows can still claim observed changes.
	Active bool
	// Closing means its process ended and only settlement remains.
	Closing bool
	Settled <-chan struct{}
	// Incomplete means its final pass failed, so what is recorded is a floor.
	// It stays listed until the next completed inventory pass.
	Incomplete bool
}

// OpenSessionWindows lists the session's unsettled and incomplete windows. Memory is the only
// record of an open window; rows from an earlier process were interrupted.
func (s *Commands) OpenSessionWindows(projectID, sessionID string) []SessionWindow {
	if s == nil {
		return nil
	}
	projectID, sessionID = strings.TrimSpace(projectID), strings.TrimSpace(sessionID)
	s.windowsMu.Lock()
	defer s.windowsMu.Unlock()
	var out []SessionWindow
	for _, window := range s.openWindows[projectID] {
		if window.sessionID == sessionID {
			out = append(out, SessionWindow{ID: window.id, Active: window.active, Closing: window.closing, Settled: window.settled, Incomplete: window.incomplete})
		}
	}
	return out
}

func (s *Commands) closeCommandWindow(ctx context.Context, w *openCommandWindow) error {
	ended := time.Now().UTC()
	s.windowsMu.Lock()
	w.closing = true
	endGrace(w)
	idle := !w.active
	anchoring := w.anchoring
	s.windowsMu.Unlock()
	if anchoring != nil {
		select {
		case <-anchoring.done:
		case <-ctx.Done():
		}
	}
	// The process has exited, so its outside folders hold their final state now.
	s.settleOutside(ctx, w)
	// Complete watcher coverage is a scheduling hint that allows close to defer
	// its final pass behind awaitSettlePeriod; settleWindowObservations still
	// forces a fresh pass whenever ChangeTokenTrusted is false.
	if w.outsideOnly || !sourcesnapshot.WatcherCoverageComplete(snapshotRoots(w.roots)) {
		settling, cancel := context.WithTimeout(ctx, windowSettlePassBudget)
		defer cancel()
		return s.settleCommandWindow(settling, w, ended)
	}
	background := context.WithoutCancel(ctx)
	go func() {
		if !idle {
			s.awaitSettlePeriod(background, nil)
		}
		// A pass that hangs must not leave a closed window claiming drift forever.
		settling, cancel := context.WithTimeout(background, windowSettlePassBudget)
		defer cancel()
		if err := s.settleCommandWindow(settling, w, ended); err != nil {
			slog.WarnContext(background, "command window settle", "window_id", w.id, "err", err)
		}
	}()
	return nil
}

// awaitSettlePeriod returns once trailing watcher events have had time to arrive,
// or stop closed.
func (s *Commands) awaitSettlePeriod(ctx context.Context, stop <-chan struct{}) {
	s.windowsMu.Lock()
	elapsed := s.windowSettle()
	s.windowsMu.Unlock()
	select {
	case <-elapsed:
	case <-stop:
	case <-ctx.Done():
	}
}

// settleWindowObservations lands what a window that may still claim has not yet
// recorded, then observes Git. An idle window owes no pass. On trusted coverage
// the request joins any pass in flight, reruns if the change token has moved since
// that pass read it, and does nothing if it has not; a failed pass owes a forced
// one. Pending observers commit their references before the caller collects the
// window, so it holds the returned release through that.
func (s *Commands) settleWindowObservations(ctx context.Context, w *openCommandWindow) (release func(), passErr, lockErr error) {
	if w.outsideOnly {
		return nil, nil, nil
	}
	s.windowsMu.Lock()
	owed, incomplete := w.active || w.incomplete, w.incomplete
	s.windowsMu.Unlock()
	if owed {
		req, err := s.boundaryRequest(ctx, w.projectID, w.roots)
		if err != nil {
			passErr = err
		} else {
			req.Force = req.Force || incomplete
			passErr = s.inventory.EnsureInventory(ctx, req)
		}
	}
	release, lockErr = s.git.lockObservations(ctx, w.projectID, w.roots)
	if release != nil {
		// HEAD may move without invalidating any working-file snapshots.
		_, gitErr := s.git.observeGitState(ctx, w.projectID, w.roots)
		passErr = errors.Join(passErr, gitErr)
	}
	return release, passErr, lockErr
}

// settleCommandWindow runs the last pass when one is still owed, stops
// attributing, and makes the row final. A failure anywhere leaves the window
// listed as incomplete until the next completed pass.
func (s *Commands) settleCommandWindow(ctx context.Context, w *openCommandWindow, ended time.Time) error {
	defer close(w.settled)
	release, passErr, lockErr := s.settleWindowObservations(ctx, w)
	if release != nil {
		defer release()
	}
	s.windowsMu.Lock()
	w.active = false
	s.windowsMu.Unlock()
	attached := w.attachedCoverage(passErr)
	w.mu.Lock()
	w.coverage = attached
	admission := w.admissionMode
	w.mu.Unlock()
	var finishErr error
	if lockErr == nil {
		finishErr = s.finishWindow(ctx, w, admission, append(attached, w.outside.decided()...), ended)
	}
	s.windowsMu.Lock()
	defer s.windowsMu.Unlock()
	w.finalized = true
	// Without its lock or its final write the row stays for in-flight observers,
	// and the next boot's recovery ends it.
	err := errors.Join(passErr, lockErr, finishErr)
	if err != nil {
		w.incomplete = true
	}
	if !w.incomplete {
		s.forgetWindow(w)
	}
	return err
}

// forgetWindow removes a settled window. Caller holds windowsMu.
func (s *Commands) forgetWindow(w *openCommandWindow) {
	held := s.openWindows[w.projectID]
	for i, candidate := range held {
		if candidate == w {
			s.openWindows[w.projectID] = append(held[:i:i], held[i+1:]...)
			break
		}
	}
	if len(s.openWindows[w.projectID]) == 0 {
		delete(s.openWindows, w.projectID)
	}
}

// notePassCompleted clears windows left incomplete on this branch: the pass
// recorded their drift as outside changes, so nothing further is owed.
func (s *Commands) notePassCompleted(projectID string, roots []RootSpec) {
	s.windowsMu.Lock()
	defer s.windowsMu.Unlock()
	for _, window := range append([]*openCommandWindow(nil), s.openWindows[projectID]...) {
		if window.outsideOnly || !window.incomplete || inventoryBranch(window.roots) != inventoryBranch(roots) {
			continue
		}
		window.incomplete = false
		if window.finalized {
			s.forgetWindow(window)
		}
	}
}

// RecoverInterruptedWindows settles rows an earlier process left running:
// memory is the only record of an open window, so all of them are interrupted.
// Their starts beyond the project stay for RecordInterruptedFolders.
// A failure leaves it to be retried; no window opens until it has succeeded.
func (s *Commands) RecoverInterruptedWindows(ctx context.Context) error {
	s.windowRecoveryMu.Lock()
	defer s.windowRecoveryMu.Unlock()
	if s.windowsRecovered {
		return nil
	}
	s.recordMu.Lock()
	defer s.recordMu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if err := s.queries.InterruptRunningSourceCommandWindows(ctx, now); err != nil {
		return err
	}
	if err := s.queries.DeleteInterruptedAttachedStarts(ctx); err != nil {
		return err
	}
	if _, err := s.queries.DeleteUnreferencedEndedSourceCommandWindows(ctx); err != nil {
		return err
	}
	s.windowsRecovered = true
	return nil
}

// attributionWindow names the window that may claim drift on these roots: one
// with a live process or still in its settle grace. Active windows of more than
// one session attribute to nobody, because nothing says whose the drift is; a
// file missing from a bulk commit is visible, and another's work staged is not.
// Within one session the newest running window wins, then the newest settling.
// An incomplete window claims nothing but still counts as a session in doubt.
// inDoubt reports that commands may have made the drift and no window claims it.
func (s *Commands) attributionWindow(projectID string, roots []RootSpec) (claimant *openCommandWindow, inDoubt bool) {
	s.windowsMu.Lock()
	defer s.windowsMu.Unlock()
	branch := inventoryBranch(roots)
	held := make([]*openCommandWindow, 0)
	session, seen := "", false
	for _, window := range s.openWindows[projectID] {
		if window.outsideOnly || inventoryBranch(window.roots) != branch || (!window.active && !window.incomplete) {
			continue
		}
		if seen && window.sessionID != session {
			return nil, true
		}
		session, seen = window.sessionID, true
		if window.active {
			held = append(held, window)
		}
	}
	for i := len(held) - 1; i >= 0; i-- {
		if !held[i].closing {
			return held[i], false
		}
	}
	if len(held) == 0 {
		return nil, seen
	}
	return held[len(held)-1], false
}

// unclaimedWindows lists every registered window on these roots, for a pass that
// has no window to attribute to.
func (s *Commands) unclaimedWindows(projectID string, roots []RootSpec) []*openCommandWindow {
	s.windowsMu.Lock()
	defer s.windowsMu.Unlock()
	branch := inventoryBranch(roots)
	var out []*openCommandWindow
	for _, window := range s.openWindows[projectID] {
		if window.outsideOnly {
			continue
		}
		if inventoryBranch(window.roots) == branch {
			out = append(out, window)
		}
	}
	return out
}

func commandWindowFromRow(row db.SourceCommandWindows) CommandWindow {
	started, _ := time.Parse(time.RFC3339Nano, row.StartedTs)
	ended, _ := time.Parse(time.RFC3339Nano, row.EndedTs)
	return CommandWindow{
		ID: row.ID, ProjectID: row.ProjectID,
		SessionID: row.SessionID, Turn: int(row.Turn), ToolCallID: row.ToolCallID,
		ToolName: row.ToolName, CommandLine: row.CommandLine,
		State: api.SourceCommandWindowState(row.State), AdmissionMode: row.AdmissionMode,
		Ordinal: row.Ordinal, StartedTS: started, EndedTS: ended,
	}
}

// CommandWindows reads windows by id; unknown ids are absent from the map.
func (s *Commands) CommandWindows(ctx context.Context, ids []string) (map[string]CommandWindow, error) {
	unique := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(unique)
	if err != nil {
		return nil, err
	}
	rows, err := s.queries.ListSourceCommandWindowsByIDs(ctx, string(raw))
	if err != nil {
		return nil, err
	}
	coverage, err := s.windowCoverage(ctx, string(raw))
	if err != nil {
		return nil, err
	}
	out := make(map[string]CommandWindow, len(rows))
	for _, row := range rows {
		window := commandWindowFromRow(row)
		window.Coverage = coverage[row.ID]
		out[row.ID] = window
	}
	return out, nil
}

// Commands attributes source observations to host command windows.
type Commands struct {
	now         func() time.Time
	openWindows map[string][]*openCommandWindow
	queries     *db.Queries
	recordMu    *sync.Mutex
	retention   *startRetention
	// startQuietWait bounds the wait for the watcher at a window's start and end.
	startQuietWait   time.Duration
	sqlDB            db.Handle
	windowRecoveryMu sync.Mutex
	windowsRecovered bool
	interrupted      interruptedFolders
	// windowSettle starts one settle period. Guarded by windowsMu.
	windowSettle func() <-chan time.Time
	windowsMu    sync.Mutex
	git          commandsGitPort
	inventory    commandsInventoryPort
	// outsideSnapshots captures the write roots beyond the project.
	outsideSnapshots outsideSnapshotPort
}

type commandsInventoryPort interface {
	EnsureInventory(ctx context.Context, req InventoryRequest) error
	InventoryState(ctx context.Context, projectID string, branch sourcebranch.ID, rootsGeneration int) (InventoryState, error)
	recordOutsideChanges(ctx context.Context, w *openCommandWindow, rootID string, spec OutsideRootSpec, start, end sourcesnapshot.Snapshot) ([]string, error)
	recordExactOutsideChange(ctx context.Context, w *openCommandWindow, rootID, absPath string, before, after outsideExactState, policy sourcescope.OutsideRecordingPolicy) error
	recordOutsideCreatedTree(ctx context.Context, w *openCommandWindow, rootID string, spec OutsideRootSpec, end sourcesnapshot.Snapshot) ([]string, error)
}

type commandsGitPort interface {
	lockObservations(ctx context.Context, projectID string, roots []RootSpec) (func(), error)
	observeGitState(ctx context.Context, projectID string, roots []RootSpec) (map[string]string, error)
}

func (s *Commands) withReadTx(tx *sql.Tx) *Commands {
	if s == nil {
		return nil
	}
	return &Commands{queries: s.queries.WithTx(tx)}
}
