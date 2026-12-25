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

func queuePromotion(t *testing.T, srv *hostapi.Server, reg project.Registry) (p *project.Project, destination string) {
	t.Helper()
	p, err := reg.Create(t.Context(), project.CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	testutil.FailErr(t, "write draft", os.WriteFile(filepath.Join(p.Roots[0].Path, "idea.txt"), []byte(p.ID), 0o600))
	destination = t.TempDir()
	_, err = srv.Admin.Project.Promotion.PromotionEngine().Create(t.Context(), p.ID, destination, false)
	testutil.FailErr(t, "queue promotion", err)
	return p, destination
}

func readProject(t *testing.T, srv *hostapi.Server, id string) wire.Project {
	t.Helper()
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+id, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("get project status = %d body = %s", w.Code, w.Body.String())
	}
	var got wire.Project
	testutil.FailErr(t, "unmarshal project", json.Unmarshal(w.Body.Bytes(), &got))
	return got
}

func TestPromotionRecoveryConfinesEachStopToItsProject(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := t.Context()
	var store db.Handle
	srv, reg := contractfixture.NewProjectOverlayTestServer(t, func(deps *hostapi.Dependencies) {
		store = deps.Core.Store.DB()
	})
	promotion := srv.Admin.Project.Promotion
	requireSaved := func(id string) {
		t.Helper()
		if got := readProject(t, srv, id); got.IsDraft || got.Promotion != nil {
			t.Fatalf("project %s is not saved: %#v", id, got.Promotion)
		}
	}

	gateBusy, _ := queuePromotion(t, srv, reg)
	sessionBusy, _ := queuePromotion(t, srv, reg)
	stopped, occupied := queuePromotion(t, srv, reg)
	healthy, _ := queuePromotion(t, srv, reg)

	testutil.FailErr(t, "hold mutation gate", promotion.MutationGate.BeginMutation(gateBusy.ID))
	session, err := promotion.Sessions.Chats.CreateForProject(ctx, sessionBusy.ID, wire.SessionPostureBuild)
	testutil.FailErr(t, "create session", err)
	setStatus := func(status string) {
		t.Helper()
		_, err := store.ExecContext(ctx, `UPDATE sessions SET status = ? WHERE id = ?`, status, session.ID)
		testutil.FailErr(t, "set session status", err)
	}
	setStatus("busy")
	theirs := filepath.Join(occupied, "theirs.txt")
	testutil.FailErr(t, "occupy destination", os.WriteFile(theirs, []byte("theirs"), 0o600))

	testutil.FailErr(t, "recover promotions", promotion.RecoverPromotions(ctx))
	requireSaved(healthy.ID)
	for id, want := range map[string]wire.ProjectPromotion{
		gateBusy.ID:    {Phase: string(project.PromotionQueued)},
		sessionBusy.ID: {Phase: string(project.PromotionQueued)},
		stopped.ID:     {Phase: string(project.PromotionStaged), RecoveryCode: string(project.PromotionRecoveryDestinationNotEmpty)},
	} {
		got := readProject(t, srv, id)
		if !got.IsDraft || got.Promotion == nil || got.Promotion.Phase != want.Phase || got.Promotion.RecoveryCode != want.RecoveryCode {
			t.Fatalf("held promotion = %#v want phase %q code %q", got.Promotion, want.Phase, want.RecoveryCode)
		}
	}

	promotion.MutationGate.EndMutation(gateBusy.ID)
	setStatus("idle")
	testutil.FailErr(t, "empty destination", os.Remove(theirs))
	for _, held := range []*project.Project{gateBusy, sessionBusy, stopped} {
		promotion.TryRunPromotion(ctx, held.ID)
		requireSaved(held.ID)
	}
}

type failingCommitRegistry struct {
	project.Registry
	projectID string
}

func (r failingCommitRegistry) CommitPromotion(ctx context.Context, projectID string) (*project.Project, error) {
	if projectID == r.projectID {
		return nil, sql.ErrConnDone
	}
	return r.Registry.CommitPromotion(ctx, projectID)
}

func TestPromotionRecoveryReturnsAStoreFailureAfterTheOtherProjects(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv, reg := contractfixture.NewProjectOverlayTestServer(t)
	failing, _ := queuePromotion(t, srv, reg)
	healthy, _ := queuePromotion(t, srv, reg)
	promotion := srv.Admin.Project.Promotion
	promotion.Registry = failingCommitRegistry{Registry: promotion.Registry, projectID: failing.ID}

	if err := promotion.RecoverPromotions(t.Context()); !errors.Is(err, sql.ErrConnDone) {
		t.Fatalf("recovery error = %v want the store failure", err)
	}
	if got := readProject(t, srv, healthy.ID); got.IsDraft || got.Promotion != nil {
		t.Fatalf("the other project is not saved: %#v", got.Promotion)
	}
}

func TestProjectReportsFilesAtItsOldDraftPlaceWhileTheyAreThere(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv, reg := contractfixture.NewProjectOverlayTestServer(t)
	p, _ := queuePromotion(t, srv, reg)
	old := p.Roots[0].Path
	testutil.FailErr(t, "recover promotions", srv.Admin.Project.Promotion.RecoverPromotions(t.Context()))
	if got := readProject(t, srv, p.ID).LeftoverDraftPath; got != "" {
		t.Fatalf("leftover draft path = %q want none", got)
	}
	testutil.FailErr(t, "create folder", os.Mkdir(old, 0o700))
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(old, "theirs.txt"), []byte("theirs"), 0o600))
	if got := readProject(t, srv, p.ID).LeftoverDraftPath; !project.SamePath(got, old) {
		t.Fatalf("leftover draft path = %q want %q", got, old)
	}
	testutil.FailErr(t, "remove folder", os.RemoveAll(old))
	if got := readProject(t, srv, p.ID).LeftoverDraftPath; got != "" {
		t.Fatalf("leftover draft path = %q after the folder went", got)
	}
}

func TestTryRunAndRecoverContinueCanceledPromotionInsteadOfSaving(t *testing.T) {
	for _, via := range []string{"try_run", "recover"} {
		t.Run(via, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			srv, reg := contractfixture.NewProjectOverlayTestServer(t)
			ctx := t.Context()
			p, dest := queuePromotion(t, srv, reg)
			promotion := srv.Admin.Project.Promotion
			// Move to installed by running with a failing commit registry.
			promotion.Registry = failingCommitRegistry{Registry: promotion.Registry, projectID: p.ID}
			if err := promotion.RecoverPromotions(ctx); !errors.Is(err, sql.ErrConnDone) {
				t.Fatalf("advance to installed error = %v want ErrConnDone", err)
			}
			promotion.Registry = reg
			added := filepath.Join(dest, "theirs.txt")
			testutil.FailErr(t, "write file into installed copy", os.WriteFile(added, []byte("keep"), 0o600))
			if _, err := promotion.PromotionEngine().Cancel(ctx, p.ID); err == nil {
				t.Fatal("cancel accepted changed copy")
			}
			got := readProject(t, srv, p.ID)
			if !got.IsDraft || got.Promotion == nil || got.LeftoverDraftPath == "" {
				t.Fatalf("project after refused cancel = %#v", got)
			}
			testutil.FailErr(t, "remove named prepared copy", os.RemoveAll(got.LeftoverDraftPath))
			if via == "try_run" {
				promotion.TryRunPromotion(ctx, p.ID)
			} else {
				testutil.FailErr(t, "recover promotions", promotion.RecoverPromotions(ctx))
			}
			after := readProject(t, srv, p.ID)
			if !after.IsDraft || after.Promotion != nil || after.LeftoverDraftPath != "" {
				t.Fatalf("project after %s = %#v want canceled draft", via, after)
			}
		})
	}
}
