package hostcontracts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/project"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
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
	var sessions *sessionstore.Repositories
	srv, reg := contractfixture.NewProjectOverlayTestServer(t, func(deps *hostapi.Dependencies) {
		sessions = deps.Core.Store
		store = sessions.DB()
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
	session, err := sessions.Sessions.Create(ctx, wire.CreateSessionRequest{ProjectID: sessionBusy.ID, Posture: wire.SessionPostureBuild}, sessionBusy.ID)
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
	testutil.FailErr(t, "wait for the background", srv.WaitForBackground(ctx))
	requireSaved(gateBusy.ID)
	setStatus("idle")
	testutil.FailErr(t, "empty destination", os.Remove(theirs))
	for _, held := range []*project.Project{sessionBusy, stopped} {
		promotion.TryRunPromotion(ctx, held.ID)
		testutil.FailErr(t, "wait for the background", srv.WaitForBackground(ctx))
		requireSaved(held.ID)
	}
}

type failingCommitRegistry struct {
	project.Registry
	projectID string
}

func (r failingCommitRegistry) CommitPromotion(ctx context.Context, projectID, identity string) (*project.Project, error) {
	if projectID == r.projectID {
		return nil, sql.ErrConnDone
	}
	return r.Registry.CommitPromotion(ctx, projectID, identity)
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
			promotion.Registry = writeHookRegistry{Registry: reg, before: func(at string) error {
				if at == string(project.PromotionCommitted) {
					return sql.ErrConnDone
				}
				return nil
			}}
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
			assertLeftoverKeepsTheirFile(t, got.LeftoverDraftPath, dest)
			testutil.FailErr(t, "remove named prepared copy", os.RemoveAll(got.LeftoverDraftPath))
			if via == "try_run" {
				promotion.TryRunPromotion(ctx, p.ID)
				testutil.FailErr(t, "wait for background", srv.WaitForBackground(ctx))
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

func TestCanceledPromotionOnBusyProjectNeverReportsWaitingForAndShowsReason(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv, reg := contractfixture.NewProjectOverlayTestServer(t)
	ctx := t.Context()
	p, dest := queuePromotion(t, srv, reg)
	promotion := srv.Admin.Project.Promotion

	// Advance to installed, then modify the installed copy so cancel stops with a reason.
	promotion.Registry = writeHookRegistry{Registry: reg, before: func(at string) error {
		if at == string(project.PromotionCommitted) {
			return sql.ErrConnDone
		}
		return nil
	}}
	if err := promotion.RecoverPromotions(ctx); !errors.Is(err, sql.ErrConnDone) {
		t.Fatalf("advance to installed error = %v want ErrConnDone", err)
	}
	promotion.Registry = reg
	testutil.FailErr(t, "write file into installed copy", os.WriteFile(filepath.Join(dest, "theirs.txt"), []byte("keep"), 0o600))
	if _, err := promotion.PromotionEngine().Cancel(ctx, p.ID); err == nil {
		t.Fatal("cancel accepted changed copy")
	}

	// Hold an active runtime so the project is busy.
	release, err := promotion.MutationGate.BeginRuntime(p.ID)
	testutil.FailErr(t, "begin active runtime", err)
	defer release()

	// Running TryRunPromotion while busy must not mark the canceled promotion as waiting
	// and must keep its stop reason visible.
	promotion.TryRunPromotion(ctx, p.ID)
	testutil.FailErr(t, "wait for background", srv.WaitForBackground(ctx))

	got := readProject(t, srv, p.ID)
	if got.Promotion == nil {
		t.Fatal("expected canceled promotion to remain while modified copy exists")
	}
	if got.Promotion.WaitingFor != "" {
		t.Fatalf("waiting_for = %q want empty for canceled promotion on busy project", got.Promotion.WaitingFor)
	}
	if got.Promotion.RecoveryCode != string(project.PromotionRecoveryStepFailed) {
		t.Fatalf("recovery_code = %q want %q", got.Promotion.RecoveryCode, project.PromotionRecoveryStepFailed)
	}
	if got.LeftoverDraftPath == "" {
		t.Fatal("expected leftover_draft_path to name preserved copy")
	}
	assertLeftoverKeepsTheirFile(t, got.LeftoverDraftPath, dest)

	// Clearing the preserved copy lets TryRunPromotion finish the cancel even while busy.
	testutil.FailErr(t, "remove named prepared copy", os.RemoveAll(got.LeftoverDraftPath))
	promotion.TryRunPromotion(ctx, p.ID)
	testutil.FailErr(t, "wait for background", srv.WaitForBackground(ctx))
	after := readProject(t, srv, p.ID)
	if !after.IsDraft || after.Promotion != nil || after.LeftoverDraftPath != "" {
		t.Fatalf("project after cancel on busy project = %#v want canceled draft", after)
	}
}

// assertLeftoverKeepsTheirFile checks that a refused cancel put the empty chosen
// folder back and that the folder it names holds the changed copy.
func assertLeftoverKeepsTheirFile(t *testing.T, leftover, dest string) {
	t.Helper()
	entries, err := os.ReadDir(dest)
	testutil.FailErr(t, "read the chosen folder after the refused cancel", err)
	if len(entries) != 0 {
		t.Fatalf("chosen folder %s after the refused cancel holds %v, want it empty", dest, entries)
	}
	kept, err := os.ReadFile(filepath.Join(leftover, "theirs.txt"))
	testutil.FailErr(t, "read changed copy at "+leftover, err)
	if string(kept) != "keep" {
		t.Fatalf("changed copy = %q, want keep", kept)
	}
}

// writeHookRegistry calls before ahead of every durable promotion write; an
// error it returns is that write's failure.
type writeHookRegistry struct {
	project.Registry
	before func(write string) error
}

func (r writeHookRegistry) AdvancePromotion(ctx context.Context, id string, from, to project.PromotionPhase, source, manifest string, code project.PromotionRecoveryCode) (*project.Promotion, error) {
	if err := r.before(string(to)); err != nil {
		return nil, err
	}
	return r.Registry.AdvancePromotion(ctx, id, from, to, source, manifest, code)
}

func (r writeHookRegistry) CommitPromotion(ctx context.Context, id, identity string) (*project.Project, error) {
	if err := r.before(string(project.PromotionCommitted)); err != nil {
		return nil, err
	}
	return r.Registry.CommitPromotion(ctx, id, identity)
}

func (r writeHookRegistry) DeletePromotion(ctx context.Context, id string) error {
	if err := r.before("intent deleted"); err != nil {
		return err
	}
	return r.Registry.DeletePromotion(ctx, id)
}

var promotionWriteNames = []string{"staged", "installed", "committed", "intent deleted"}

func requestPromotion(ctx context.Context, srv *hostapi.Server, projectID, destination string) int {
	req := contractfixture.NewAuthedRequest(http.MethodPost, "/v1/projects/"+projectID+"/promotion",
		strings.NewReader(`{"root_path":"`+destination+`"}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w.Code
}

func TestSaveOutlivesTheWindowThatAskedForIt(t *testing.T) {
	for _, write := range promotionWriteNames {
		t.Run(write, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			srv, reg := contractfixture.NewProjectOverlayTestServer(t)
			p, err := reg.Create(t.Context(), project.CreateParams{Draft: true})
			testutil.FailErr(t, "create draft", err)
			testutil.FailErr(t, "write draft", os.WriteFile(filepath.Join(p.Roots[0].Path, "idea.txt"), []byte("idea"), 0o600))
			window, reload := context.WithCancel(t.Context())
			defer reload()
			reached := false
			srv.Admin.Project.Promotion.Registry = writeHookRegistry{Registry: reg, before: func(at string) error {
				if at == write {
					reached = true
					reload()
				}
				return nil
			}}
			requestPromotion(window, srv, p.ID, t.TempDir())
			testutil.FailErr(t, "wait for the background", srv.WaitForBackground(t.Context()))
			if got := readProject(t, srv, p.ID); !reached || got.IsDraft || got.Promotion != nil {
				t.Fatalf("project after the reload (write reached: %t) = %#v", reached, got.Promotion)
			}
		})
	}
}

// A save asked for while a request of the project still runs goes on after it.
func TestSaveGoesOnOnceTheProjectIsFree(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv, reg := contractfixture.NewProjectOverlayTestServer(t)
	p, err := reg.Create(t.Context(), project.CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	release, err := srv.Admin.Project.Promotion.MutationGate.BeginRuntime(p.ID)
	testutil.FailErr(t, "begin a request", err)
	if code := requestPromotion(t.Context(), srv, p.ID, t.TempDir()); code != http.StatusAccepted {
		t.Fatalf("save status = %d want accepted", code)
	}
	release()
	testutil.FailErr(t, "wait for the background", srv.WaitForBackground(t.Context()))
	if got := readProject(t, srv, p.ID); got.IsDraft || got.Promotion != nil {
		t.Fatalf("project after the request ended = %#v", got.Promotion)
	}
}

// A project whose save ended says so and can go on, whichever write failed.
func TestSaveThatEndedOnAStoreFailureCanBeRetriedOrCanceled(t *testing.T) {
	for _, write := range promotionWriteNames {
		for _, cancel := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/cancel=%t", write, cancel), func(t *testing.T) {
				t.Setenv("HOME", t.TempDir())
				srv, reg := contractfixture.NewProjectOverlayTestServer(t)
				p, err := reg.Create(t.Context(), project.CreateParams{Draft: true})
				testutil.FailErr(t, "create draft", err)
				testutil.FailErr(t, "write draft", os.WriteFile(filepath.Join(p.Roots[0].Path, "idea.txt"), []byte("idea"), 0o600))
				fail := true
				srv.Admin.Project.Promotion.Registry = writeHookRegistry{Registry: reg, before: func(at string) error {
					if fail && at == write {
						return sql.ErrConnDone
					}
					return nil
				}}
				destination := t.TempDir()
				if code := requestPromotion(t.Context(), srv, p.ID, destination); code != http.StatusInternalServerError {
					t.Fatalf("save status = %d want the store failure", code)
				}
				got := readProject(t, srv, p.ID)
				if got.Promotion == nil || got.Promotion.RecoveryCode != "store_failed" {
					t.Fatalf("project after the failure = %#v want store_failed", got.Promotion)
				}
				renamed, err := reg.Patch(t.Context(), p.ID, project.PatchParams{Name: new("Renamed")})
				testutil.FailErr(t, "rename the project", err)
				if code := project.ToAPI(renamed).Promotion.RecoveryCode; code != "store_failed" {
					t.Fatalf("an unrelated change reports %q", code)
				}
				listed, err := reg.List(t.Context())
				testutil.FailErr(t, "list projects", err)
				if len(listed) != 1 || project.ToAPI(&listed[0]).Promotion.RecoveryCode != "store_failed" {
					t.Fatalf("listed projects = %#v", listed)
				}
				fail = false
				if !cancel {
					if code := requestPromotion(t.Context(), srv, p.ID, destination); code != http.StatusCreated {
						t.Fatalf("retry status = %d", code)
					}
					if got := readProject(t, srv, p.ID); got.IsDraft || got.Promotion != nil {
						t.Fatalf("project after the retry = %#v", got.Promotion)
					}
					return
				}
				w := httptest.NewRecorder()
				srv.ServeHTTP(w, contractfixture.NewAuthedRequest(http.MethodDelete, "/v1/projects/"+p.ID+"/promotion", nil))
				got = readProject(t, srv, p.ID)
				wantCommitted := write == "intent deleted"
				if wantCommitted {
					if w.Code != http.StatusConflict || got.IsDraft || got.Promotion == nil {
						t.Fatalf("post-commit cancel status = %d, isDraft = %t, promotion = %#v, want 409 non-draft with promotion", w.Code, got.IsDraft, got.Promotion)
					}
					savedBytes, err := os.ReadFile(filepath.Join(destination, "idea.txt"))
					testutil.FailErr(t, "read committed destination bytes", err)
					if string(savedBytes) != "idea" {
						t.Fatalf("committed destination bytes = %q, want %q", savedBytes, "idea")
					}
					return
				}
				if w.Code != http.StatusNoContent || !got.IsDraft || got.Promotion != nil {
					t.Fatalf("pre-commit cancel status = %d, isDraft = %t, promotion = %#v, want 204 draft with nil promotion", w.Code, got.IsDraft, got.Promotion)
				}
				draftBytes, err := os.ReadFile(filepath.Join(p.Roots[0].Path, "idea.txt"))
				testutil.FailErr(t, "read draft bytes after cancel", err)
				if string(draftBytes) != "idea" {
					t.Fatalf("draft bytes after cancel = %q, want %q", draftBytes, "idea")
				}
				_, err = srv.Admin.Project.Promotion.PromotionEngine().Create(t.Context(), p.ID, destination, false)
				testutil.FailErr(t, "queue another save", err)
				if got := readProject(t, srv, p.ID); got.Promotion.RecoveryCode != "" {
					t.Fatalf("a new save starts as %q", got.Promotion.RecoveryCode)
				}
			})
		}
	}
}

func TestRepeatedSaveFinishesPendingCancelWithConflict(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv, reg := contractfixture.NewProjectOverlayTestServer(t)
	p, err := reg.Create(t.Context(), project.CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	testutil.FailErr(t, "write draft", os.WriteFile(filepath.Join(p.Roots[0].Path, "idea.txt"), []byte("keep"), 0o600))
	destination := t.TempDir()

	// Create a queued promotion and simulate a prepared copy with a foreign file
	// so DELETE /promotion stops with cancel_requested=true.
	promo, err := srv.Admin.Project.Promotion.PromotionEngine().Create(t.Context(), p.ID, destination, false)
	testutil.FailErr(t, "create promotion", err)
	testutil.FailErr(t, "create prepared copy", os.MkdirAll(promo.StagePath, 0o700))
	testutil.FailErr(t, "write foreign file", os.WriteFile(filepath.Join(promo.StagePath, "foreign.txt"), []byte("user"), 0o600))

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, contractfixture.NewAuthedRequest(http.MethodDelete, "/v1/projects/"+p.ID+"/promotion", nil))
	if w.Code == http.StatusNoContent {
		t.Fatalf("cancel status = %d want stop on changed copy", w.Code)
	}
	stored, err := reg.GetPromotion(t.Context(), p.ID)
	testutil.FailErr(t, "read pending promotion", err)
	if !stored.CancelRequested {
		t.Fatalf("promotion after stopped cancel = %#v want pending cancel", stored)
	}

	// Move the changed copy aside, then send the same save request.
	testutil.FailErr(t, "move changed copy aside", os.Rename(promo.StagePath, filepath.Join(t.TempDir(), "aside")))
	if code := requestPromotion(t.Context(), srv, p.ID, destination); code != http.StatusConflict {
		t.Fatalf("repeated save during pending cancel status = %d want 409 Conflict", code)
	}
	afterCancel := readProject(t, srv, p.ID)
	if !afterCancel.IsDraft || afterCancel.Promotion != nil {
		t.Fatalf("project after finished cancel = draft:%t promo:%#v want draft with no row", afterCancel.IsDraft, afterCancel.Promotion)
	}

	// A second save request now succeeds.
	if code := requestPromotion(t.Context(), srv, p.ID, destination); code != http.StatusCreated {
		t.Fatalf("second save status = %d want 201 Created", code)
	}
	saved := readProject(t, srv, p.ID)
	if saved.IsDraft || saved.Promotion != nil {
		t.Fatalf("project after second save = draft:%t promo:%#v want saved", saved.IsDraft, saved.Promotion)
	}
	if got, readErr := os.ReadFile(filepath.Join(destination, "idea.txt")); readErr != nil || string(got) != "keep" {
		t.Fatalf("installed idea.txt = %q err=%v", got, readErr)
	}
}

func TestPromoteAttachAndRetryRefuseTrailingSpaceFolderAndSymlink(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	srv, reg := contractfixture.NewProjectOverlayTestServer(t)

	parent := t.TempDir()
	plain := filepath.Join(parent, "work")
	spaced := filepath.Join(parent, "work ")
	symlinkToSpaced := filepath.Join(parent, "link-work")
	testutil.FailErr(t, "mkdir plain", os.MkdirAll(plain, 0o700))
	testutil.FailErr(t, "mkdir spaced", os.MkdirAll(spaced, 0o700))
	testutil.FailErr(t, "symlink spaced", os.Symlink(spaced, symlinkToSpaced))

	wantPlain, err := filepath.EvalSymlinks(plain)
	testutil.FailErr(t, "eval plain", err)

	p, err := reg.Create(t.Context(), project.CreateParams{Draft: true})
	testutil.FailErr(t, "create draft project", err)
	testutil.FailErr(t, "seed draft file", os.WriteFile(filepath.Join(p.Roots[0].Path, "notes.md"), []byte("exact folder"), 0o644))

	// Saving to work  or to a symlink resolving to work  is refused and leaves work untouched.
	for _, target := range []string{spaced, symlinkToSpaced} {
		if code := requestPromotion(t.Context(), srv, p.ID, target); code != http.StatusBadRequest {
			t.Fatalf("save to %q status = %d, want 400 Bad Request", target, code)
		}
		if _, statErr := os.Stat(filepath.Join(wantPlain, "notes.md")); !os.IsNotExist(statErr) {
			t.Fatalf("sibling folder %q unexpectedly received notes.md after refused save to %q", wantPlain, target)
		}
		got := readProject(t, srv, p.ID)
		if !got.IsDraft || got.Promotion != nil {
			t.Fatalf("project after refused save to %q = draft:%t promo:%#v, want untouched draft", target, got.IsDraft, got.Promotion)
		}
	}

	// Queue a save to work, then retry with work  and with the symlink: both are refused and leave work untouched.
	engine := project.NewPromotionEngine(reg, nil)
	promo, err := engine.Create(t.Context(), p.ID, plain, false)
	testutil.FailErr(t, "queue promotion to plain folder", err)
	if promo.DestinationPath != wantPlain {
		t.Fatalf("queued destination = %q, want %q", promo.DestinationPath, wantPlain)
	}
	for _, target := range []string{spaced, symlinkToSpaced} {
		if code := requestPromotion(t.Context(), srv, p.ID, target); code != http.StatusBadRequest && code != http.StatusConflict {
			t.Fatalf("retry with %q status = %d, want 400 Bad Request or 409 Conflict", target, code)
		}
		if _, statErr := os.Stat(filepath.Join(wantPlain, "notes.md")); !os.IsNotExist(statErr) {
			t.Fatalf("sibling folder %q unexpectedly changed on refused retry with %q", wantPlain, target)
		}
	}

	// Completing the save to work succeeds, and attaching work  or the symlink is refused.
	if code := requestPromotion(t.Context(), srv, p.ID, plain); code != http.StatusCreated {
		t.Fatalf("retry with plain folder status = %d, want 201 Created", code)
	}
	saved := readProject(t, srv, p.ID)
	if saved.IsDraft || len(saved.Roots) != 1 || saved.Roots[0].Path != wantPlain {
		t.Fatalf("saved project = draft:%t roots:%+v, want saved into %q", saved.IsDraft, saved.Roots, wantPlain)
	}
	for _, target := range []string{spaced, symlinkToSpaced} {
		body, err := json.Marshal(map[string]any{"path": target})
		testutil.FailErr(t, "marshal attach root", err)
		attachReq := contractfixture.NewAuthedRequest(http.MethodPost, "/v1/projects/"+p.ID+"/roots", strings.NewReader(string(body)))
		attachReq.Header.Set("Content-Type", "application/json")
		attachW := httptest.NewRecorder()
		srv.ServeHTTP(attachW, attachReq)
		if attachW.Code != http.StatusBadRequest {
			t.Fatalf("attach %q status = %d body = %s, want 400 Bad Request", target, attachW.Code, attachW.Body.String())
		}
	}
	afterAttach := readProject(t, srv, p.ID)
	if len(afterAttach.Roots) != 1 || afterAttach.Roots[0].Path != wantPlain {
		t.Fatalf("roots after refused attaches = %+v, want only %q", afterAttach.Roots, wantPlain)
	}
}

type getHookRegistry struct {
	project.Registry
	onGet func(p *project.Project)
}

func (r *getHookRegistry) Get(ctx context.Context, id string) (*project.Project, error) {
	p, err := r.Registry.Get(ctx, id)
	if err == nil && r.onGet != nil {
		r.onGet(p)
	}
	return p, err
}

func TestPromoteDoesNotAnswerForReplacedDestination(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv, reg := contractfixture.NewProjectOverlayTestServer(t)
	p, err := reg.Create(t.Context(), project.CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	testutil.FailErr(t, "write draft", os.WriteFile(filepath.Join(p.Roots[0].Path, "idea.txt"), []byte("idea"), 0o600))

	destA := t.TempDir()
	destB := t.TempDir()
	wantDestB, err := filepath.EvalSymlinks(destB)
	testutil.FailErr(t, "eval destB", err)

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce sync.Once
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	hook := &getHookRegistry{
		Registry: reg,
		onGet: func(got *project.Project) {
			// Pause before the mutation lock, while the queued save can still be canceled.
			if got != nil && got.Promotion != nil && got.Promotion.Phase == project.PromotionQueued {
				triggered := false
				enterOnce.Do(func() {
					triggered = true
					close(entered)
				})
				if triggered {
					<-release
				}
			}
		},
	}
	srv.Admin.Project.Promotion.Registry = hook

	codeCh := make(chan int, 1)
	go func() {
		codeCh <- requestPromotion(t.Context(), srv, p.ID, destA)
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for executeDraftPromote to read promotion A")
	}

	// Cancel destination A and queue destination B while request A is paused.
	cancel := httptest.NewRecorder()
	srv.ServeHTTP(cancel, contractfixture.NewAuthedRequest(http.MethodDelete, "/v1/projects/"+p.ID+"/promotion", nil))
	if cancel.Code != http.StatusNoContent {
		t.Fatalf("cancel promotion A: status %d, body %s", cancel.Code, cancel.Body.String())
	}
	_, err = project.NewPromotionEngine(reg, nil).Create(t.Context(), p.ID, destB, false)
	testutil.FailErr(t, "queue promotion B", err)

	releaseOnce.Do(func() { close(release) })
	code := <-codeCh
	if code != http.StatusConflict {
		t.Fatalf("request A status = %d, want 409 Conflict when replaced by destination B", code)
	}
	got := readProject(t, srv, p.ID)
	if !got.IsDraft || got.Promotion == nil || got.Promotion.DestinationPath != wantDestB {
		t.Fatalf("project after request A conflict = draft:%t promo:%#v, want queued draft for %q", got.IsDraft, got.Promotion, wantDestB)
	}
}

func TestPromoteWindowCloseWritesAcceptedStatus(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv, reg := contractfixture.NewProjectOverlayTestServer(t)
	p, err := reg.Create(t.Context(), project.CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	testutil.FailErr(t, "write draft", os.WriteFile(filepath.Join(p.Roots[0].Path, "idea.txt"), []byte("idea"), 0o600))

	window, cancelWindow := context.WithCancel(t.Context())
	defer cancelWindow()
	srv.Admin.Project.Promotion.Registry = writeHookRegistry{Registry: reg, before: func(at string) error {
		if at == "staged" {
			cancelWindow()
		}
		return nil
	}}
	code := requestPromotion(window, srv, p.ID, t.TempDir())
	if code != http.StatusAccepted {
		t.Fatalf("canceled-window promote status = %d, want 202 Accepted", code)
	}
	testutil.FailErr(t, "wait for background", srv.WaitForBackground(t.Context()))
}

func TestPromoteTransientWaitingStatePublishesProjectEvent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv, reg := contractfixture.NewProjectOverlayTestServer(t)
	p, err := reg.Create(t.Context(), project.CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)

	release, err := srv.Admin.Project.Promotion.MutationGate.BeginRuntime(p.ID)
	testutil.FailErr(t, "begin runtime", err)
	defer release()

	ch, unsub, err := srv.Admin.Project.Projects.Events.Subscribe(t.Context(), events.Subscription{
		Project: p.ID,
		Viewer:  testutil.HostOwner(),
	})
	testutil.FailErr(t, "subscribe project events", err)
	defer unsub()

	if code := requestPromotion(t.Context(), srv, p.ID, t.TempDir()); code != http.StatusAccepted {
		t.Fatalf("busy promote status = %d, want 202 Accepted", code)
	}

	deadline := time.After(3 * time.Second)
	for {
		select {
		case env := <-ch:
			if env.Topic != wire.EventTopicProject {
				continue
			}
			raw, err := json.Marshal(env.Data)
			testutil.FailErr(t, "marshal event data", err)
			var ev wire.ProjectEvent
			testutil.FailErr(t, "unmarshal project event", json.Unmarshal(raw, &ev))
			if ev.ID == p.ID && ev.Project != nil && ev.Project.Promotion != nil && ev.Project.Promotion.WaitingFor != "" {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for project event announcing promotion waiting state")
		}
	}
}
