package sourceledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/timelayout"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
)

// InventoryRequest identifies one immutable project-root composition.
type InventoryRequest struct {
	ProjectID       string
	RootsGeneration int
	Roots           []RootSpec
	// Force runs a pass even when the recorded state looks current.
	Force bool
	// Verify controls how the underlying snapshot pass checks admitted files.
	Verify         sourcesnapshot.Verify
	requestedEpoch string
}

// InventoryState is the read-side status for source views and diagnostics.
type InventoryState struct {
	ProjectID           string
	RequestedGeneration int
	CompletedGeneration int
	Phase               InventoryPhase
	Complete            bool
	FileCount           int64
	RequestedAt         time.Time
	StartedAt           time.Time
	CompletedAt         time.Time
	EpochToken          string
	SnapshotID          string
}

// EnsureInventory returns once a pass that began after the call, or a recorded
// state that answers it, covers the request.
func (s *Inventory) EnsureInventory(ctx context.Context, req InventoryRequest) error {
	if s == nil || strings.TrimSpace(req.ProjectID) == "" || req.RootsGeneration < 0 {
		return nil
	}
	req.ProjectID = strings.TrimSpace(req.ProjectID)
	req.Roots = append([]RootSpec(nil), req.Roots...)
	// Change tokens avoid redundant inventory passes.
	req.requestedEpoch = sourcesnapshot.ChangeToken(snapshotRoots(req.Roots))
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if stale, err := s.inventoryRequestStale(ctx, req); err != nil || stale {
			return err
		}
		pass, err := s.joinPass(ctx, req)
		if err != nil {
			return err
		}
		if pass == nil {
			recorded, err := s.inventoryRecorded(ctx, req)
			if err != nil || recorded {
				return err
			}
			if pass, err = s.startPass(ctx, req); err != nil {
				return err
			}
		}
		if _, err = pass.call.Wait(ctx); !errors.Is(err, errPassSuperseded) {
			return err
		}
	}
}

// inventoryRecorded reports whether the last completed pass already answers req.
func (s *Inventory) inventoryRecorded(ctx context.Context, req InventoryRequest) (bool, error) {
	if req.Force || req.Verify == sourcesnapshot.VerifyContent {
		return false, nil
	}
	state, err := s.InventoryState(ctx, req.ProjectID, inventoryBranch(req.Roots), req.RootsGeneration)
	if err != nil {
		return false, err
	}
	return state.CompletedGeneration > req.RootsGeneration ||
		state.CompletedGeneration == req.RootsGeneration &&
			state.EpochToken == req.requestedEpoch &&
			s.epochReusable(state.CompletedAt, req.Roots), nil
}

// inventoryRequestStale reports whether req targets a deleted project or a
// roots_generation already superseded by a newer attach/detach mutation.
func (s *Inventory) inventoryRequestStale(ctx context.Context, req InventoryRequest) (bool, error) {
	proj, err := s.queries.GetProjectByID(ctx, req.ProjectID)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return int64(req.RootsGeneration) < proj.RootsGeneration, nil
}

// epochReusable reports whether a non-forced, non-VerifyContent inventory
// request may use a reading from at with the same epoch token: the last ready
// state, or a pass that began then.
// On platforms with an ordered watcher barrier and complete coverage, an
// unchanged change token proves no watched file changed. Otherwise (incomplete
// coverage or an unproven platform barrier), the change token is only a
// scheduling hint, so reuse is intentionally bounded to
// repochange.CoverageRevalidationInterval for non-authoritative callers;
// authoritative boundaries (command window start/close, VerifyContent, Force)
// bypass reuse.
func (s *Inventory) epochReusable(at time.Time, roots []RootSpec) bool {
	if sourcesnapshot.ChangeTokenTrusted(snapshotRoots(roots)) {
		return true
	}
	return !repochange.WatchCoverage{}.RevalidationDue(at, s.now())
}

func (s *Inventory) now() time.Time {
	if s.inventoryNow != nil {
		return s.inventoryNow()
	}
	return time.Now()
}

func (s *Inventory) runInventoryGeneration(ctx context.Context, req InventoryRequest) error {
	now := timelayout.Format(time.Now().UTC())
	if err := s.queries.QueueSourceInventory(ctx, db.QueueSourceInventoryParams{
		ProjectID: req.ProjectID, BranchID: inventoryBranch(req.Roots).String(), RequestedGeneration: int64(req.RootsGeneration),
		RequestedEpoch: req.requestedEpoch, RequestedTs: now,
	}); err != nil {
		return err
	}
	updated, err := s.queries.MarkSourceInventoryScanning(ctx, db.MarkSourceInventoryScanningParams{
		StartedTs: now, ProjectID: req.ProjectID, BranchID: inventoryBranch(req.Roots).String(), RequestedGeneration: int64(req.RootsGeneration),
	})
	if err != nil {
		return err
	}
	if updated == 0 {
		return nil
	}
	started := time.Now()
	slog.InfoContext(ctx, "source inventory scanning",
		"project_id", req.ProjectID, "roots_generation", req.RootsGeneration, "roots", len(req.Roots))
	outcome, snapshotID, completedEpoch, scanErr := s.reconcileInventoryRequest(ctx, req)
	if cause := context.Cause(ctx); errors.Is(cause, errPassSuperseded) {
		return cause
	}
	completed := timelayout.Format(time.Now().UTC())
	if scanErr != nil {
		_, markErr := s.queries.MarkSourceInventoryError(ctx, db.MarkSourceInventoryErrorParams{
			CompletedTs: completed, LastError: inventoryErrorText(scanErr),
			ProjectID: req.ProjectID, BranchID: inventoryBranch(req.Roots).String(), RequestedGeneration: int64(req.RootsGeneration),
		})
		slog.WarnContext(ctx, "source inventory failed",
			"project_id", req.ProjectID, "duration_ms", time.Since(started).Milliseconds(), "err", scanErr)
		s.signalInventoryMoved(ctx, req)
		if markErr != nil {
			return errors.Join(scanErr, markErr)
		}
		return scanErr
	}
	readyRows, err := s.queries.MarkSourceInventoryReady(ctx, db.MarkSourceInventoryReadyParams{
		CompletedGeneration: int64(req.RootsGeneration), CompletedEpoch: completedEpoch,
		SnapshotID: snapshotID, FileCount: int64(outcome.files), CompletedTs: completed,
		ProjectID: req.ProjectID, BranchID: inventoryBranch(req.Roots).String(), RequestedGeneration: int64(req.RootsGeneration),
	})
	if err != nil {
		return err
	}
	if readyRows == 0 {
		return nil
	}
	s.commands.notePassCompleted(req.ProjectID, req.Roots)
	slog.InfoContext(ctx, "source inventory ready",
		"project_id", req.ProjectID, "duration_ms", time.Since(started).Milliseconds(),
		"files", outcome.files, "recorded", outcome.recorded)
	s.signalInventoryMoved(ctx, req)
	return nil
}

// signalInventoryMoved tells projections the inventory phase changed. The
// phase is a fact consumers present, so every completion announces itself.
func (s *Inventory) signalInventoryMoved(ctx context.Context, req InventoryRequest) {
	if err := sourcefeed.EmitProjectSignal(ctx, req.ProjectID, rootRefsOf(req.Roots)); err != nil {
		slog.WarnContext(ctx, "source inventory signal", "project_id", req.ProjectID, "err", err)
	}
}

func (s *Inventory) reconcileInventoryRequest(
	ctx context.Context,
	req InventoryRequest,
) (outcome reconcileOutcome, snapshotID, epoch string, err error) {
	if s.inventoryReconcile != nil {
		count, err := s.inventoryReconcile(ctx, req.ProjectID, req.Roots)
		return reconcileOutcome{files: count}, "test-inventory", req.requestedEpoch, err
	}
	if s.snapshots == nil {
		return reconcileOutcome{}, "", "", errors.New("source snapshot store is not configured")
	}
	release, err := s.git.lockObservations(ctx, req.ProjectID, req.Roots)
	if err != nil {
		return reconcileOutcome{}, "", "", err
	}
	defer release()
	positions := s.git.positions(ctx, req.Roots)
	snapshot, err := s.snapshots.Ensure(ctx, sourcesnapshot.Request{Roots: snapshotRoots(req.Roots), Verify: req.Verify})
	if err != nil {
		return reconcileOutcome{}, "", "", err
	}
	// Preserve a changed token for the next inventory signal.
	if snapshot.Quality != sourcesnapshot.CaptureExact {
		now := timelayout.Format(time.Now().UTC())
		if err := s.queries.QueueSourceInventory(ctx, db.QueueSourceInventoryParams{
			ProjectID: req.ProjectID, BranchID: inventoryBranch(req.Roots).String(), RequestedGeneration: int64(req.RootsGeneration),
			RequestedEpoch: sourcesnapshot.ChangeToken(snapshotRoots(req.Roots)), RequestedTs: now,
		}); err != nil {
			return reconcileOutcome{}, "", "", err
		}
	}
	// Observe ref movements before attributing file changes. Failed observations
	// leave external changes unattributed.
	transitionByRoot, gitErr := s.git.observeGitState(ctx, req.ProjectID, req.Roots)
	if gitErr != nil {
		transitionByRoot = nil
	}
	cause := observationCause{}
	cause.window, cause.inDoubt = s.commands.attributionWindow(req.ProjectID, req.Roots)
	outcome, err = s.reconcileSnapshot(ctx, req.ProjectID, snapshot, req.Roots, transitionByRoot, cause)
	if err != nil {
		return outcome, snapshot.ID, req.requestedEpoch, err
	}
	// A file that never rests makes the pass inexact, not the position.
	if gitErr == nil {
		s.notePositions(req, positions)
	}
	return outcome, snapshot.ID, req.requestedEpoch, nil
}

// HeadMovedSincePass reports whether any root's own Git position differs from
// the one the last pass read before it listed the files. A commit that the app
// makes is announced by the app and by the watch. An unknown position counts as
// moved.
func (s *Inventory) HeadMovedSincePass(ctx context.Context, projectID string, roots []RootSpec) bool {
	now := s.git.positions(ctx, roots)
	s.inventoryMu.Lock()
	defer s.inventoryMu.Unlock()
	seen := s.passPositions[InventoryRequest{ProjectID: projectID, Roots: roots}.scopeKey()]
	for _, root := range roots {
		before, recorded := seen[root.ID]
		current, readable := now[root.ID]
		if !recorded || !readable || !before.Equal(current) {
			return true
		}
	}
	return false
}

func (s *Inventory) notePositions(req InventoryRequest, positions map[string]gitstate.State) {
	s.inventoryMu.Lock()
	defer s.inventoryMu.Unlock()
	if s.passPositions == nil {
		s.passPositions = make(map[string]map[string]gitstate.State)
	}
	s.passPositions[req.scopeKey()] = positions
}

func snapshotRoots(roots []RootSpec) []sourcesnapshot.Root {
	out := make([]sourcesnapshot.Root, 0, len(roots))
	for _, root := range roots {
		out = append(out, sourcesnapshot.Root{Path: cleanRootPath(root.Path)})
	}
	return out
}

// InventoryState returns a generation-aware lifecycle without starting work.
func (s *Inventory) InventoryState(ctx context.Context, projectID string, branch sourcebranch.ID, rootsGeneration int) (InventoryState, error) {
	out := InventoryState{
		ProjectID: projectID, RequestedGeneration: rootsGeneration,
		CompletedGeneration: -1, Phase: InventoryUninitialized,
	}
	if s == nil || strings.TrimSpace(projectID) == "" {
		return out, nil
	}
	row, err := s.queries.GetSourceInventoryState(ctx, db.GetSourceInventoryStateParams{ProjectID: projectID, BranchID: branch.String()})
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.RequestedGeneration = int(row.RequestedGeneration)
	out.CompletedGeneration = int(row.CompletedGeneration)
	out.FileCount = row.FileCount
	out.EpochToken = row.CompletedEpoch
	out.SnapshotID = row.SnapshotID
	out.Complete = row.CompletedGeneration == int64(rootsGeneration) &&
		row.CompletedEpoch != "" && row.CompletedEpoch == row.RequestedEpoch
	if out.Complete {
		out.Phase = InventoryReady
	} else {
		out.Phase = InventoryPhase(row.Phase)
	}
	out.RequestedAt = parseInventoryTime(row.RequestedTs)
	out.StartedAt = parseInventoryTime(row.StartedTs)
	out.CompletedAt = parseInventoryTime(row.CompletedTs)
	return out, nil
}

func parseInventoryTime(raw string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, raw)
	return t
}

func inventoryErrorText(err error) string {
	if err == nil {
		return ""
	}
	const max = 500
	text := strings.TrimSpace(err.Error())
	if len(text) > max {
		text = text[:max]
	}
	return fmt.Sprintf("inventory: %s", text)
}

// A session binds at most one checkout; other roots retain their base branch.
func inventoryBranch(roots []RootSpec) sourcebranch.ID {
	for _, root := range roots {
		if root.BranchID != sourcebranch.Trunk {
			return root.BranchID
		}
	}
	return sourcebranch.Trunk
}
func (r InventoryRequest) scopeKey() string {
	return r.ProjectID + "\x00" + inventoryBranch(r.Roots).String()
}

// Inventory schedules source observations and reconciles current heads.
type Inventory struct {
	inventoryMu        sync.Mutex
	inventoryNow       func() time.Time
	inventoryReconcile func(context.Context, string, []RootSpec) (int, error)
	inventorySuspended map[string]int
	passes             map[string]*scopePasses
	passPositions      map[string]map[string]gitstate.State
	queries            *db.Queries
	recordMu           *sync.Mutex
	snapshots          *sourcesnapshot.Store
	sqlDB              db.Handle
	commands           inventoryCommandsPort
	git                inventoryGitPort
	retention          inventoryRetentionPort
	writer             observationRecorder
}

// Observation recording shares mutation admission and the writer's transaction.
type observationRecorder interface {
	prepare(context.Context, []RecordInput) (*preparedRecording, error)
	mutationObservationScope(context.Context, *sql.Tx, string) (MutationObservationScope, error)
}

type inventoryCommandsPort interface {
	attributionWindow(projectID string, roots []RootSpec) (claimant *openCommandWindow, inDoubt bool)
	notePassCompleted(projectID string, roots []RootSpec)
	unclaimedWindows(projectID string, roots []RootSpec) []*openCommandWindow
}

type inventoryGitPort interface {
	lockObservations(ctx context.Context, projectID string, roots []RootSpec) (func(), error)
	observeGitState(ctx context.Context, projectID string, roots []RootSpec) (map[string]string, error)
	positions(ctx context.Context, roots []RootSpec) map[string]gitstate.State
}

type inventoryRetentionPort interface {
	readVerifiedBlob(ctx context.Context, sha256 string) ([]byte, bool, error)
}
