package hostcontracts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestHandlePromoteProjectSavesScratchIntoFolder(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	srv, reg := contractfixture.NewProjectOverlayTestServer(t)

	p, err := reg.Create(t.Context(), project.CreateParams{Draft: true})
	testutil.FailErr(t, "create draft project", err)
	if len(p.Roots) != 1 {
		t.Fatalf("expected 1 scratch root on draft create, got %d", len(p.Roots))
	}
	beforeRootID := p.Roots[0].ID
	scratch := p.Roots[0].Path
	testutil.FailErr(t, "seed scratch file", os.WriteFile(filepath.Join(scratch, "notes.md"), []byte("draft work"), 0o644))

	folder := t.TempDir()
	req := contractfixture.NewAuthedRequest(http.MethodPost, "/v1/projects/"+p.ID+"/promotion",
		strings.NewReader(`{"root_path":"`+folder+`"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("promote status = %d body = %s", w.Code, w.Body.String())
	}

	var got wire.Project
	testutil.FailErr(t, "unmarshal project", json.Unmarshal(w.Body.Bytes(), &got))
	if got.IsDraft {
		t.Fatalf("project still draft after promote")
	}
	if len(got.Roots) != 1 {
		t.Fatalf("expected 1 root after promote, got %d", len(got.Roots))
	}
	if got.Roots[0].ID != beforeRootID {
		t.Fatalf("root id changed on promote: got %q want %q", got.Roots[0].ID, beforeRootID)
	}
	folderResolved := got.Roots[0].Path
	if data, readErr := os.ReadFile(filepath.Join(folderResolved, "notes.md")); readErr != nil || string(data) != "draft work" {
		t.Fatalf("saved file = %q err=%v", data, readErr)
	}
	if _, statErr := os.Stat(scratch); !os.IsNotExist(statErr) {
		t.Fatalf("scratch dir still present after save: err=%v", statErr)
	}
}

func TestHandlePromoteProjectRejectsNonEmptyFolder(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	srv, reg := contractfixture.NewProjectOverlayTestServer(t)

	p, err := reg.Create(t.Context(), project.CreateParams{Draft: true})
	testutil.FailErr(t, "create draft project", err)

	folder := t.TempDir()
	testutil.FailErr(t, "make folder non-empty", os.WriteFile(filepath.Join(folder, "existing.txt"), []byte("x"), 0o644))

	req := contractfixture.NewAuthedRequest(http.MethodPost, "/v1/projects/"+p.ID+"/promotion",
		strings.NewReader(`{"root_path":"`+folder+`"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d body = %s", w.Code, w.Body.String())
	}
	var errBody wire.ErrorResponse
	testutil.FailErr(t, "unmarshal error", json.Unmarshal(w.Body.Bytes(), &errBody))
	if errBody.Code != "folder_not_empty" {
		t.Fatalf("error code = %q want folder_not_empty (body=%s)", errBody.Code, w.Body.String())
	}
}

func TestHandlePromoteProjectRejectsDifferentQueuedSettings(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv, reg := contractfixture.NewProjectOverlayTestServer(t)
	p, err := reg.Create(t.Context(), project.CreateParams{Draft: true})
	testutil.FailErr(t, "create draft project", err)
	destination := t.TempDir()
	_, err = srv.Admin.Project.Promotion.PromotionEngine().Create(t.Context(), p.ID, destination, true)
	testutil.FailErr(t, "create promotion", err)

	req := contractfixture.NewAuthedRequest(http.MethodPost, "/v1/projects/"+p.ID+"/promotion",
		strings.NewReader(`{"root_path":"`+destination+`","init_git":false}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("promote status = %d want %d body = %s", w.Code, http.StatusConflict, w.Body.String())
	}
	var errBody wire.ErrorResponse
	testutil.FailErr(t, "unmarshal error", json.Unmarshal(w.Body.Bytes(), &errBody))
	if errBody.Code != "promotion_conflict" {
		t.Fatalf("error code = %q want promotion_conflict", errBody.Code)
	}
}

func TestHandleCancelProjectPromotion(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv, reg := contractfixture.NewProjectOverlayTestServer(t)
	p, err := reg.Create(t.Context(), project.CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	destination := t.TempDir()
	_, err = srv.Admin.Project.Promotion.PromotionEngine().Create(t.Context(), p.ID, destination, false)
	testutil.FailErr(t, "create promotion", err)

	req := contractfixture.NewAuthedRequest(http.MethodDelete, "/v1/projects/"+p.ID+"/promotion", nil)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("cancel status = %d body = %s", w.Code, w.Body.String())
	}
	projAfter, err := reg.Get(t.Context(), p.ID)
	testutil.FailErr(t, "get project after cancel", err)
	got := project.ToAPI(projAfter)
	if !got.IsDraft || got.Promotion != nil || len(got.Roots) != 1 || got.Roots[0].Kind != string(project.RootKindDraft) {
		t.Fatalf("canceled project = %#v", got)
	}
}

func TestPromotionRecoveryConfinesAFailedStepToItsProject(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := t.Context()
	srv, reg := contractfixture.NewProjectOverlayTestServer(t)
	engine := srv.Admin.Project.Promotion.PromotionEngine()
	queue := func() (string, string) {
		t.Helper()
		p, err := reg.Create(ctx, project.CreateParams{Draft: true})
		testutil.FailErr(t, "create draft", err)
		testutil.FailErr(t, "write draft", os.WriteFile(filepath.Join(p.Roots[0].Path, "idea.txt"), []byte(p.ID), 0o600))
		destination := t.TempDir()
		_, err = engine.Create(ctx, p.ID, destination, false)
		testutil.FailErr(t, "queue promotion", err)
		return p.ID, destination
	}
	healthy, _ := queue()
	blocked, occupied := queue()
	testutil.FailErr(t, "occupy destination", os.WriteFile(filepath.Join(occupied, "theirs.txt"), []byte("kept"), 0o600))

	testutil.FailErr(t, "recover promotions", srv.Admin.Project.Promotion.RecoverPromotions(ctx))

	done, err := reg.Get(ctx, healthy)
	testutil.FailErr(t, "read healthy project", err)
	if done.IsDraft || done.Promotion != nil {
		t.Fatalf("healthy promotion did not finish: %#v", done)
	}
	held, err := reg.Get(ctx, blocked)
	testutil.FailErr(t, "read blocked project", err)
	if !held.IsDraft || held.Promotion == nil || held.Promotion.Phase != project.PromotionStaged || held.Promotion.RecoveryCode != project.PromotionRecoveryDestinationNotEmpty || held.Promotion.LastError == "" {
		t.Fatalf("blocked promotion = %#v", held.Promotion)
	}
	req := contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+blocked, nil)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("get blocked project status = %d body = %s", w.Code, w.Body.String())
	}
	var gotWire wire.Project
	testutil.FailErr(t, "unmarshal blocked project", json.Unmarshal(w.Body.Bytes(), &gotWire))
	if gotWire.Promotion == nil || gotWire.Promotion.Phase != string(project.PromotionStaged) || gotWire.Promotion.RecoveryCode != string(project.PromotionRecoveryDestinationNotEmpty) {
		t.Fatalf("wire blocked promotion = %#v", gotWire.Promotion)
	}
	if got, err := os.ReadFile(filepath.Join(held.Roots[0].Path, "idea.txt")); err != nil || string(got) != blocked {
		t.Fatalf("blocked draft = %q err=%v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(occupied, "theirs.txt")); err != nil || string(got) != "kept" {
		t.Fatalf("occupied destination = %q err=%v", got, err)
	}
}

func TestPromotionRecoveryIsolatesBusyGateAndInvalidPathsAndRetriesSafely(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := t.Context()
	var store db.Handle
	var gate *project.MutationGate
	srv, reg := contractfixture.NewProjectOverlayTestServer(t, func(deps *hostapi.Dependencies) {
		store = deps.Core.Store.DB()
		gate = deps.Core.MutationGate
	})
	engine := srv.Admin.Project.Promotion.PromotionEngine()
	queue := func() string {
		t.Helper()
		p, err := reg.Create(ctx, project.CreateParams{Draft: true})
		testutil.FailErr(t, "create draft", err)
		testutil.FailErr(t, "write draft", os.WriteFile(filepath.Join(p.Roots[0].Path, "idea.txt"), []byte(p.ID), 0o600))
		_, err = engine.Create(ctx, p.ID, t.TempDir(), false)
		testutil.FailErr(t, "queue promotion", err)
		return p.ID
	}

	healthyID := queue()
	gateBusyID := queue()
	sessionBusyID := queue()
	badPathID := queue()

	// Hold mutation gate for gateBusyID.
	testutil.FailErr(t, "hold mutation gate", gate.BeginMutation(gateBusyID))

	// Create a busy session for sessionBusyID so ProjectPromoteQuiescent returns false.
	createdSess, err := srv.Admin.Project.Promotion.Sessions.Chats.CreateForProject(ctx, sessionBusyID, wire.SessionPostureBuild)
	testutil.FailErr(t, "create busy session", err)
	_, err = store.ExecContext(ctx, `UPDATE sessions SET status = 'busy' WHERE id = ?`, createdSess.ID)
	testutil.FailErr(t, "mark session busy", err)

	// Corrupt stage_path for badPathID so validatePromotionPaths fails.
	_, err = store.ExecContext(ctx, `UPDATE project_promotions SET stage_path = ? WHERE project_id = ?`, "/tmp/bad-stage", badPathID)
	testutil.FailErr(t, "corrupt stage path", err)

	// Boot recovery must succeed: healthy completes, busy/path failures are isolated.
	testutil.FailErr(t, "recover promotions with mixed failures", srv.Admin.Project.Promotion.RecoverPromotions(ctx))

	healthy, err := reg.Get(ctx, healthyID)
	testutil.FailErr(t, "get healthy", err)
	if healthy.IsDraft || healthy.Promotion != nil {
		t.Fatalf("healthy promotion did not finish: %#v", healthy)
	}
	badPath, err := reg.Get(ctx, badPathID)
	testutil.FailErr(t, "get badPath", err)
	if badPath.Promotion == nil || badPath.Promotion.RecoveryCode != project.PromotionRecoveryStepFailed {
		t.Fatalf("badPath promotion = %#v want step_failed", badPath.Promotion)
	}
	for _, id := range []string{gateBusyID, sessionBusyID} {
		held, getErr := reg.Get(ctx, id)
		testutil.FailErr(t, "get deferred "+id, getErr)
		if !held.IsDraft || held.Promotion == nil || held.Promotion.Phase != project.PromotionQueued {
			t.Fatalf("deferred project %s = %#v want queued promotion", id, held)
		}
	}

	// Release busy conditions and verify both deferred projects complete cleanly on retry.
	gate.EndMutation(gateBusyID)
	_, err = store.ExecContext(ctx, `UPDATE sessions SET status = 'idle' WHERE id = ?`, createdSess.ID)
	testutil.FailErr(t, "mark session idle", err)

	srv.Admin.Project.Promotion.TryRunPromotion(ctx, gateBusyID)
	srv.Admin.Project.Promotion.TryRunPromotion(ctx, sessionBusyID)

	for _, id := range []string{gateBusyID, sessionBusyID} {
		done, getErr := reg.Get(ctx, id)
		testutil.FailErr(t, "get retried "+id, getErr)
		if done.IsDraft || done.Promotion != nil {
			t.Fatalf("retried project %s did not finish: %#v", id, done)
		}
	}
}

func TestPromotionRecoveryPreservesRemovalConflictAcrossSweepAndClearsResolvedResidual(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := t.Context()
	srv, reg := contractfixture.NewProjectOverlayTestServer(t)
	engine := srv.Admin.Project.Promotion.PromotionEngine()

	// Project 1: committed promotion with an unknown removal_conflict collision.
	pConflict, err := reg.Create(ctx, project.CreateParams{Draft: true})
	testutil.FailErr(t, "create conflict draft", err)
	conflictSource := pConflict.Roots[0].Path
	testutil.FailErr(t, "seed conflict draft", os.WriteFile(filepath.Join(conflictSource, "a.txt"), []byte("a"), 0o600))
	conflictDest := t.TempDir()
	_, err = engine.Create(ctx, pConflict.ID, conflictDest, false)
	testutil.FailErr(t, "create conflict promotion", err)
	collisionPath := filepath.Clean(conflictSource) + ".paintedwolf-promote-removal"
	testutil.FailErr(t, "seed unknown collision", os.WriteFile(collisionPath, []byte("keep-me"), 0o600))

	// Startup recovery hits removal_conflict, preserves collision, does not fail boot.
	testutil.FailErr(t, "startup recovery with collision", srv.Admin.Project.Promotion.RecoverPromotions(ctx))
	held, err := reg.Get(ctx, pConflict.ID)
	testutil.FailErr(t, "get conflict project", err)
	if held.Promotion == nil || held.Promotion.Phase != project.PromotionCommitted || held.Promotion.RecoveryCode != project.PromotionRecoveryRemovalConflict {
		t.Fatalf("conflict promotion = %#v want committed removal_conflict", held.Promotion)
	}

	// Periodic sweep preserves the collision and cleans an orphan sibling.
	dataDir := filepath.Dir(filepath.Dir(conflictSource))
	orphanDir := filepath.Join(filepath.Dir(conflictSource), "orphan-dir")
	testutil.FailErr(t, "seed orphan dir", os.MkdirAll(orphanDir, 0o700))
	removed, err := project.ReconcileHostStorage(dataDir, map[string]struct{}{pConflict.ID: {}})
	testutil.FailErr(t, "periodic sweep", err)
	if removed != 1 {
		t.Fatalf("removed = %d want 1", removed)
	}
	if _, statErr := os.Lstat(orphanDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("orphan survived sweep: %v", statErr)
	}
	if data, readErr := os.ReadFile(collisionPath); readErr != nil || string(data) != "keep-me" {
		t.Fatalf("collision after sweep = %q err=%v", data, readErr)
	}

	// Retry while collision exists still preserves collision.
	testutil.FailErr(t, "retry recovery while collision exists", srv.Admin.Project.Promotion.RecoverPromotions(ctx))
	if data, readErr := os.ReadFile(collisionPath); readErr != nil || string(data) != "keep-me" {
		t.Fatalf("collision after retry = %q err=%v", data, readErr)
	}

	// Remove collision, then retry recovery to complete cleanly.
	testutil.FailErr(t, "remove collision", os.Remove(collisionPath))
	testutil.FailErr(t, "retry recovery after collision removed", srv.Admin.Project.Promotion.RecoverPromotions(ctx))
	done, err := reg.Get(ctx, pConflict.ID)
	testutil.FailErr(t, "get finished conflict project", err)
	if done.Promotion != nil {
		t.Fatalf("promotion still present after collision removed: %#v", done.Promotion)
	}
}

func TestPromotionRecoveryClearsVerifiedResidualAndPropagatesStoreFailure(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := t.Context()
	var store db.Handle
	srv, reg := contractfixture.NewProjectOverlayTestServer(t, func(deps *hostapi.Dependencies) {
		store = deps.Core.Store.DB()
	})
	engine := srv.Admin.Project.Promotion.PromotionEngine()

	p, err := reg.Create(ctx, project.CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	source := p.Roots[0].Path
	testutil.FailErr(t, "seed draft", os.WriteFile(filepath.Join(source, "note.txt"), []byte("note"), 0o600))
	_, err = engine.Create(ctx, p.ID, t.TempDir(), false)
	testutil.FailErr(t, "queue promotion", err)
	testutil.FailErr(t, "complete promotion", srv.Admin.Project.Promotion.RecoverPromotions(ctx))

	// Record unowned_draft_content residual while the unowned path still exists.
	testutil.FailErr(t, "recreate unowned draft", os.MkdirAll(source, 0o700))
	testutil.FailErr(t, "write unowned file", os.WriteFile(filepath.Join(source, "keep.txt"), []byte("keep"), 0o600))
	_, err = store.ExecContext(ctx, `UPDATE projects SET promotion_residual_code = ?, promotion_residual_path = ? WHERE id = ?`,
		string(project.PromotionResidualUnownedDraft), source, p.ID)
	testutil.FailErr(t, "seed residual", err)

	// While unowned path exists, RecoverPromotions preserves both files and residual facts.
	testutil.FailErr(t, "recover with residual present", srv.Admin.Project.Promotion.RecoverPromotions(ctx))
	withResidual, err := reg.Get(ctx, p.ID)
	testutil.FailErr(t, "get with residual", err)
	if withResidual.PromotionResidual == nil || withResidual.PromotionResidual.Code != project.PromotionResidualUnownedDraft {
		t.Fatalf("residual cleared prematurely: %#v", withResidual.PromotionResidual)
	}

	// Once user removes the unowned path, RecoverPromotions verifies and clears residual facts.
	testutil.FailErr(t, "remove unowned draft", os.RemoveAll(source))
	testutil.FailErr(t, "recover after residual removed", srv.Admin.Project.Promotion.RecoverPromotions(ctx))
	cleared, err := reg.Get(ctx, p.ID)
	testutil.FailErr(t, "get after residual cleared", err)
	if cleared.PromotionResidual != nil {
		t.Fatalf("residual not cleared after verified removal: %#v", cleared.PromotionResidual)
	}

	// Structural store failure must propagate without destructive recovery.
	p2, err := reg.Create(ctx, project.CreateParams{Draft: true})
	testutil.FailErr(t, "create second draft", err)
	source2 := p2.Roots[0].Path
	testutil.FailErr(t, "seed second draft", os.WriteFile(filepath.Join(source2, "keep2.txt"), []byte("keep2"), 0o600))
	_, err = engine.Create(ctx, p2.ID, t.TempDir(), false)
	testutil.FailErr(t, "queue second promotion", err)

	origRegistry := srv.Admin.Project.Promotion.Registry
	srv.Admin.Project.Promotion.Registry = failingStoreRegistry{Registry: origRegistry, err: sql.ErrConnDone}
	defer func() { srv.Admin.Project.Promotion.Registry = origRegistry }()

	if recErr := srv.Admin.Project.Promotion.RecoverPromotions(ctx); !errors.Is(recErr, sql.ErrConnDone) {
		t.Fatalf("RecoverPromotions error = %v want sql.ErrConnDone", recErr)
	}
	if data, readErr := os.ReadFile(filepath.Join(source2, "keep2.txt")); readErr != nil || string(data) != "keep2" {
		t.Fatalf("draft destroyed on structural store failure: %q err=%v", data, readErr)
	}
}

type failingStoreRegistry struct {
	project.Registry
	err error
}

func (r failingStoreRegistry) ListPromotions(context.Context) ([]project.Promotion, error) {
	return nil, r.err
}

type failingPromotionOpRegistry struct {
	project.Registry
	targetProjectID string
	commitErr       error
	deleteErr       error
	getPromotionErr error
}

func (r failingPromotionOpRegistry) GetPromotion(ctx context.Context, projectID string) (*project.Promotion, error) {
	if projectID == r.targetProjectID && r.getPromotionErr != nil {
		return nil, r.getPromotionErr
	}
	return r.Registry.GetPromotion(ctx, projectID)
}

func (r failingPromotionOpRegistry) CommitPromotion(ctx context.Context, projectID string) (*project.Project, error) {
	if projectID == r.targetProjectID && r.commitErr != nil {
		return nil, r.commitErr
	}
	return r.Registry.CommitPromotion(ctx, projectID)
}

func (r failingPromotionOpRegistry) DeletePromotion(ctx context.Context, projectID string, residual *project.PromotionResidual) error {
	if projectID == r.targetProjectID && r.deleteErr != nil {
		return r.deleteErr
	}
	return r.Registry.DeletePromotion(ctx, projectID, residual)
}

func TestPromotionRecoveryPropagatesCommitAndDeleteRegistryFailuresWithBusyPeer(t *testing.T) {
	for _, tc := range []struct {
		name      string
		commitErr error
		deleteErr error
	}{
		{name: "CommitPromotion_fails_while_bookkeeping_succeeds", commitErr: sql.ErrConnDone},
		{name: "DeletePromotion_fails_while_bookkeeping_succeeds", deleteErr: sql.ErrConnDone},
		{name: "CommitPromotion_mixed_sentinel_and_store_error", commitErr: errors.Join(project.ErrPromotionPhase, sql.ErrConnDone)},
		{name: "DeletePromotion_mixed_notfound_and_store_error", deleteErr: errors.Join(project.ErrPromotionNotFound, sql.ErrConnDone)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			ctx := t.Context()
			srv, reg := contractfixture.NewProjectOverlayTestServer(t)
			engine := srv.Admin.Project.Promotion.PromotionEngine()

			pFail, err := reg.Create(ctx, project.CreateParams{Draft: true})
			testutil.FailErr(t, "create failing project", err)
			failSource := pFail.Roots[0].Path
			testutil.FailErr(t, "seed failing draft", os.WriteFile(filepath.Join(failSource, "fail.txt"), []byte("fail"), 0o600))
			_, err = engine.Create(ctx, pFail.ID, t.TempDir(), false)
			testutil.FailErr(t, "queue failing promotion", err)

			pBusy, err := reg.Create(ctx, project.CreateParams{Draft: true})
			testutil.FailErr(t, "create busy project", err)
			busySource := pBusy.Roots[0].Path
			testutil.FailErr(t, "seed busy draft", os.WriteFile(filepath.Join(busySource, "busy.txt"), []byte("busy"), 0o600))
			_, err = engine.Create(ctx, pBusy.ID, t.TempDir(), false)
			testutil.FailErr(t, "queue busy promotion", err)

			// Seed an orphan draft sibling to prove destructive follow-on does not run.
			orphanPath := filepath.Join(filepath.Dir(failSource), "orphan-must-survive")
			testutil.FailErr(t, "seed orphan", os.MkdirAll(orphanPath, 0o700))

			// Hold pBusy in mutation gate (mixed causes: recoverable busy + structural store error).
			testutil.FailErr(t, "lock busy project", srv.Admin.Project.Promotion.MutationGate.BeginMutation(pBusy.ID))
			locked := true
			defer func() {
				if locked {
					srv.Admin.Project.Promotion.MutationGate.EndMutation(pBusy.ID)
				}
			}()

			origRegistry := srv.Admin.Project.Promotion.Registry
			srv.Admin.Project.Promotion.Registry = failingPromotionOpRegistry{
				Registry:        origRegistry,
				targetProjectID: pFail.ID,
				commitErr:       tc.commitErr,
				deleteErr:       tc.deleteErr,
			}

			recErr := srv.Admin.Project.Promotion.RecoverPromotions(ctx)
			if !errors.Is(recErr, sql.ErrConnDone) {
				t.Fatalf("RecoverPromotions error = %v, want sql.ErrConnDone", recErr)
			}
			var stepErr *project.PromotionStepError
			if errors.As(recErr, &stepErr) {
				t.Fatalf("RecoverPromotions wrapped structural store failure as PromotionStepError: %v", recErr)
			}
			// Zero destructive follow-on: orphan draft must survive because ReconcileDraftRoots was skipped.
			if _, statErr := os.Lstat(orphanPath); statErr != nil {
				t.Fatalf("orphan draft was removed during structural store failure: %v", statErr)
			}
			// Busy peer remained safely deferred and untouched.
			if data, readErr := os.ReadFile(filepath.Join(busySource, "busy.txt")); readErr != nil || string(data) != "busy" {
				t.Fatalf("busy project draft altered: %q err=%v", data, readErr)
			}

			// Restore healthy registry and release busy project: busy project recovers independently.
			srv.Admin.Project.Promotion.Registry = origRegistry
			srv.Admin.Project.Promotion.MutationGate.EndMutation(pBusy.ID)
			locked = false
			srv.Admin.Project.Promotion.TryRunPromotion(ctx, pBusy.ID)
			doneBusy, err := reg.Get(ctx, pBusy.ID)
			testutil.FailErr(t, "get recovered busy project", err)
			if doneBusy.IsDraft || doneBusy.Promotion != nil {
				t.Fatalf("busy project did not recover independently: %#v", doneBusy)
			}
		})
	}
}

func TestPromotionRecoveryRejectsStepErrorJoinedWithStructuralFailure(t *testing.T) {
	stepErr := &project.PromotionStepError{
		Phase: project.PromotionCommitted,
		Code:  project.PromotionRecoveryCleanupFailed,
		Err:   project.ErrPromotionCleanupFailed,
	}

	t.Run("mixed_step_and_structural_halts_before_residual_and_draft_cleanup", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		ctx := t.Context()
		var store db.Handle
		srv, reg := contractfixture.NewProjectOverlayTestServer(t, func(deps *hostapi.Dependencies) {
			store = deps.Core.Store.DB()
		})
		engine := srv.Admin.Project.Promotion.PromotionEngine()

		pMixed, err := reg.Create(ctx, project.CreateParams{Draft: true})
		testutil.FailErr(t, "create mixed project", err)
		mixedSource := pMixed.Roots[0].Path
		testutil.FailErr(t, "seed mixed draft", os.WriteFile(filepath.Join(mixedSource, "a.txt"), []byte("a"), 0o600))
		_, err = engine.Create(ctx, pMixed.ID, t.TempDir(), false)
		testutil.FailErr(t, "queue mixed promotion", err)

		pResidual, err := reg.Create(ctx, project.CreateParams{Draft: true})
		testutil.FailErr(t, "create residual peer", err)
		missingPath := filepath.Join(t.TempDir(), "already-removed")
		_, err = store.ExecContext(ctx, `UPDATE projects SET promotion_residual_code = ?, promotion_residual_path = ? WHERE id = ?`,
			string(project.PromotionResidualUnownedDraft), missingPath, pResidual.ID)
		testutil.FailErr(t, "seed resolved residual", err)

		orphanPath := filepath.Join(filepath.Dir(mixedSource), "orphan-mixed-must-survive")
		testutil.FailErr(t, "seed orphan", os.MkdirAll(orphanPath, 0o700))

		origRegistry := srv.Admin.Project.Promotion.Registry
		srv.Admin.Project.Promotion.Registry = failingPromotionOpRegistry{
			Registry:        origRegistry,
			targetProjectID: pMixed.ID,
			getPromotionErr: errors.Join(stepErr, sql.ErrConnDone),
		}

		recErr := srv.Admin.Project.Promotion.RecoverPromotions(ctx)
		if !errors.Is(recErr, sql.ErrConnDone) {
			t.Fatalf("RecoverPromotions error = %v, want sql.ErrConnDone", recErr)
		}
		gotResidual, err := reg.Get(ctx, pResidual.ID)
		testutil.FailErr(t, "get residual peer", err)
		if gotResidual.PromotionResidual == nil {
			t.Fatal("reconcilePromotionResiduals ran despite mixed step+structural failure")
		}
		if _, statErr := os.Lstat(orphanPath); statErr != nil {
			t.Fatalf("orphan draft was removed during mixed step+structural failure: %v", statErr)
		}
	})

	t.Run("recoverable_step_only_control_permits_residual_cleanup", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		ctx := t.Context()
		var store db.Handle
		srv, reg := contractfixture.NewProjectOverlayTestServer(t, func(deps *hostapi.Dependencies) {
			store = deps.Core.Store.DB()
		})
		engine := srv.Admin.Project.Promotion.PromotionEngine()

		pStep, err := reg.Create(ctx, project.CreateParams{Draft: true})
		testutil.FailErr(t, "create step project", err)
		stepSource := pStep.Roots[0].Path
		testutil.FailErr(t, "seed step draft", os.WriteFile(filepath.Join(stepSource, "b.txt"), []byte("b"), 0o600))
		_, err = engine.Create(ctx, pStep.ID, t.TempDir(), false)
		testutil.FailErr(t, "queue step promotion", err)

		pResidual, err := reg.Create(ctx, project.CreateParams{Draft: true})
		testutil.FailErr(t, "create residual peer", err)
		missingPath := filepath.Join(t.TempDir(), "already-removed")
		_, err = store.ExecContext(ctx, `UPDATE projects SET promotion_residual_code = ?, promotion_residual_path = ? WHERE id = ?`,
			string(project.PromotionResidualUnownedDraft), missingPath, pResidual.ID)
		testutil.FailErr(t, "seed resolved residual", err)

		origRegistry := srv.Admin.Project.Promotion.Registry
		srv.Admin.Project.Promotion.Registry = failingPromotionOpRegistry{
			Registry:        origRegistry,
			targetProjectID: pStep.ID,
			getPromotionErr: stepErr,
		}

		if recErr := srv.Admin.Project.Promotion.RecoverPromotions(ctx); recErr != nil {
			t.Fatalf("RecoverPromotions error = %v, want nil for confined step-only error", recErr)
		}
		gotResidual, err := reg.Get(ctx, pResidual.ID)
		testutil.FailErr(t, "get residual peer after confined step recovery", err)
		if gotResidual.PromotionResidual != nil {
			t.Fatalf("resolved residual was not cleared during confined step-only recovery: %#v", gotResidual.PromotionResidual)
		}
	})
}
