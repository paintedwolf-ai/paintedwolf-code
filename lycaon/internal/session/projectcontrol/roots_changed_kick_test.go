package projectcontrol

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	sessioncatalog "github.com/lycaon/lycaon/internal/session/catalog"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestEnqueueRootsChangedKickExtendsPendingNoticeBeforeNextTurn(t *testing.T) {
	ctx := t.Context()
	reg := projecttest.NewRegistry(t)
	apiDir, webDir, docsDir := t.TempDir(), t.TempDir(), t.TempDir()
	created, err := reg.Create(ctx, project.CreateParams{
		Roots: []project.AttachRootParams{{Path: apiDir, Label: "api"}, {Path: webDir, Label: "web"}},
	})
	testutil.FailErr(t, "create project", err)

	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()})
	kicks := &kick.KickEngine{}
	kicks.SetPromptEngine(engine)
	anchorReg, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "load anchor registry", err)
	bus := anchor.NewBus(kicks)
	bus.SetSessions(testutil.ChatSession)
	bus.SetRegistry(anchorReg)

	var history projectroot.History
	sessions := &detachSessions{sessions: []*api.Session{
		{ID: "sess-1", ProjectID: created.ID, WorkspaceRootID: created.Roots[0].ID, Status: api.SessionStatusIdle},
		{ID: "other", ProjectID: "other-project", Status: api.SessionStatusIdle},
	}}
	svc := New(sessions, nil, nil, nil, nil, nil, nil)
	svc.SetAnchors(bus)
	svc.SetRootHistory(&history)

	// No-op root set records and notifies nothing.
	initial := project.RootRefsFrom(created)
	svc.EnqueueRootsChangedKick(ctx, created.ID, initial, initial)
	if _, ok := kicks.PeekPendingKickID("sess-1"); ok {
		t.Fatal("unchanged roots queued a kick")
	}

	// Change 1 before the next turn: attach docs.
	attached, err := reg.AttachRoot(ctx, created.ID, project.AttachRootParams{Path: docsDir, Label: "docs"})
	testutil.FailErr(t, "attach docs", err)
	svc.EnqueueRootsChangedKick(ctx, created.ID, project.RootRefsFrom(attached.Before), project.RootRefsFrom(attached.After))

	// Change 2 before that turn runs: rename web -> site.
	siteLabel := "site"
	renamed, err := reg.PatchRoot(ctx, created.ID, attached.After.Roots[1].ID, project.PatchRootParams{Label: &siteLabel})
	testutil.FailErr(t, "rename web", err)
	svc.EnqueueRootsChangedKick(ctx, created.ID, project.RootRefsFrom(renamed.Before), project.RootRefsFrom(renamed.After))

	// Change 3 before that turn runs: detach docs. So only the rename remains net,
	// while add+rename before a turn extends the single pending notice.
	secondDocsDir := t.TempDir()
	attachedExtra, err := reg.AttachRoot(ctx, created.ID, project.AttachRootParams{Path: secondDocsDir, Label: "extra"})
	testutil.FailErr(t, "attach extra", err)
	svc.EnqueueRootsChangedKick(ctx, created.ID, project.RootRefsFrom(attachedExtra.Before), project.RootRefsFrom(attachedExtra.After))

	detachedDocs, err := reg.DetachRoot(ctx, created.ID, attached.Added.ID)
	testutil.FailErr(t, "detach docs", err)
	svc.EnqueueRootsChangedKick(ctx, created.ID, project.RootRefsFrom(detachedDocs.Before), project.RootRefsFrom(detachedDocs.After))

	// Exactly one notice is delivered at the turn boundary, naming both changes.
	kickID := kicks.TakePendingKickIDUnless("sess-1", nil)
	if kickID != "coordinator-roots-changed" {
		t.Fatalf("pending kick = %q want coordinator-roots-changed", kickID)
	}
	text, lease, ok, err := kicks.RenderPendingNudge(ctx, "sess-1", kick.CoordinatorKickRenderContext{Reader: postureReader(t, false, false)})
	testutil.FailErr(t, "render roots changed nudge", err)
	if !ok {
		t.Fatal("expected rendered roots changed nudge")
	}
	kicks.AckPendingNudge("sess-1", lease)
	if next := kicks.TakePendingKickIDUnless("sess-1", nil); next != "" {
		t.Fatalf("second roots changed kick queued: %q", next)
	}
	for _, want := range []string{"added $extra;", "renamed $web → $site", "• $api", "• $site", "• $extra"} {
		if !strings.Contains(text, want) {
			t.Fatalf("extended notice missing %q:\n%s", want, text)
		}
	}
	if _, ok := kicks.PeekPendingKickID("other"); ok {
		t.Fatal("foreign session received roots changed kick")
	}

	// History still recorded the transient docs folder as retired.
	current := project.RootRefsFrom(detachedDocs.After)
	if r, stale := history.View(created.ID).StaleLabel(current, "docs"); !stale || r.Reason != projectroot.RootDetached {
		t.Fatalf("transient docs retirement = %+v,%v", r, stale)
	}
	if r, stale := history.View(created.ID).StaleLabel(current, "web"); !stale || r.Reason != projectroot.RootRenamed || r.Successor.Label != "site" {
		t.Fatalf("renamed web retirement = %+v,%v", r, stale)
	}

	// After the turn consumed the first notice, a new change starts a fresh notice.
	detachedExtra, err := reg.DetachRoot(ctx, created.ID, attachedExtra.Added.ID)
	testutil.FailErr(t, "detach extra", err)
	svc.EnqueueRootsChangedKick(ctx, created.ID, project.RootRefsFrom(detachedExtra.Before), project.RootRefsFrom(detachedExtra.After))
	if got := kicks.TakePendingKickIDUnless("sess-1", nil); got != "coordinator-roots-changed" {
		t.Fatalf("next turn kick = %q", got)
	}
	text2, lease2, ok, err := kicks.RenderPendingNudge(ctx, "sess-1", kick.CoordinatorKickRenderContext{Reader: postureReader(t, false, false)})
	testutil.FailErr(t, "render second nudge", err)
	if !ok || !strings.Contains(text2, "removed $extra") || strings.Contains(text2, "renamed $web") {
		t.Fatalf("second turn notice = %q", text2)
	}
	kicks.AckPendingNudge("sess-1", lease2)

	// Attaching and detaching the same folder before a turn runs drops the pending notice.
	transientDir := t.TempDir()
	attachedTransient, err := reg.AttachRoot(ctx, created.ID, project.AttachRootParams{Path: transientDir, Label: "transient"})
	testutil.FailErr(t, "attach transient", err)
	svc.EnqueueRootsChangedKick(ctx, created.ID, project.RootRefsFrom(attachedTransient.Before), project.RootRefsFrom(attachedTransient.After))
	detachedTransient, err := reg.DetachRoot(ctx, created.ID, attachedTransient.Added.ID)
	testutil.FailErr(t, "detach transient", err)
	svc.EnqueueRootsChangedKick(ctx, created.ID, project.RootRefsFrom(detachedTransient.Before), project.RootRefsFrom(detachedTransient.After))
	if _, ok := kicks.PeekPendingKickID("sess-1"); ok {
		t.Fatal("net-empty change left a pending kick")
	}
}

func TestEnqueuePostureChangedKickCoalescesAndDropsNoOp(t *testing.T) {
	ctx := t.Context()
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()})
	kicks := &kick.KickEngine{}
	kicks.SetPromptEngine(engine)
	anchorReg, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "load anchor registry", err)
	bus := anchor.NewBus(kicks)
	bus.SetSessions(testutil.ChatSession)
	bus.SetRegistry(anchorReg)

	sessions := &detachSessions{sessions: []*api.Session{
		{ID: "sess-1", ProjectID: "proj-1", Status: api.SessionStatusIdle},
		{ID: "other", ProjectID: "proj-2", Status: api.SessionStatusIdle},
	}}
	svc := New(sessions, nil, nil, nil, nil, nil, nil)
	svc.SetAnchors(bus)

	// Moving between light and balanced does not alter outside-folder write review.
	svc.EnqueuePostureChangedKick(ctx, "proj-1", gate.PostureBalanced, gate.PostureLight)
	if _, ok := kicks.PeekPendingKickID("sess-1"); ok {
		t.Fatal("balanced -> light queued a posture kick")
	}
	svc.EnqueuePostureChangedKick(ctx, "proj-1", gate.PostureLight, gate.PostureBalanced)
	if _, ok := kicks.PeekPendingKickID("sess-1"); ok {
		t.Fatal("light -> balanced queued a posture kick")
	}

	// Crossing into strict queues one notice for the project's sessions only.
	svc.EnqueuePostureChangedKick(ctx, "proj-1", gate.PostureBalanced, gate.PostureStrict)
	if _, ok := kicks.PeekPendingKickID("other"); ok {
		t.Fatal("foreign project session received posture kick")
	}
	if got := kicks.TakePendingKickIDUnless("sess-1", nil); got != "coordinator-posture-changed" {
		t.Fatalf("pending kick = %q want coordinator-posture-changed", got)
	}
	text, lease, ok, err := kicks.RenderPendingNudge(ctx, "sess-1", kick.CoordinatorKickRenderContext{Reader: postureReader(t, true, false)})
	testutil.FailErr(t, "render strict posture nudge", err)
	if !ok || strings.TrimSpace(text) == "" {
		t.Fatalf("strict nudge = %q (ok=%v)", text, ok)
	}
	kicks.AckPendingNudge("sess-1", lease)

	// Repeated changes before the next turn coalesce; strict -> balanced -> light delivers one non-strict notice.
	svc.EnqueuePostureChangedKick(ctx, "proj-1", gate.PostureStrict, gate.PostureBalanced)
	svc.EnqueuePostureChangedKick(ctx, "proj-1", gate.PostureBalanced, gate.PostureLight)
	if got := kicks.TakePendingKickIDUnless("sess-1", nil); got != "coordinator-posture-changed" {
		t.Fatalf("coalesced pending kick = %q want coordinator-posture-changed", got)
	}
	text2, lease2, ok, err := kicks.RenderPendingNudge(ctx, "sess-1", kick.CoordinatorKickRenderContext{Reader: postureReader(t, false, false)})
	testutil.FailErr(t, "render non-strict posture nudge", err)
	if !ok || strings.TrimSpace(text2) != "Confined programs can now write standard caches without a separate review." {
		t.Fatalf("non-strict nudge = %q (ok=%v)", text2, ok)
	}
	kicks.AckPendingNudge("sess-1", lease2)
	if extra := kicks.TakePendingKickIDUnless("sess-1", nil); extra != "" {
		t.Fatalf("duplicate posture kick queued: %q", extra)
	}

	// Reverting balanced -> strict -> balanced before the next turn drops the pending notice.
	svc.EnqueuePostureChangedKick(ctx, "proj-1", gate.PostureBalanced, gate.PostureStrict)
	svc.EnqueuePostureChangedKick(ctx, "proj-1", gate.PostureStrict, gate.PostureBalanced)
	if _, ok := kicks.PeekPendingKickID("sess-1"); ok {
		t.Fatal("reverted posture change left a pending kick")
	}
}

func TestRepositoryApprovalsOverlayTighteningChangesPromptAndEnqueuesNotice(t *testing.T) {
	ctx := t.Context()
	reg := projecttest.NewRegistry(t)
	projectDir := t.TempDir()
	created, err := reg.Create(ctx, project.CreateParams{
		Roots: []project.AttachRootParams{{Path: projectDir, Label: "app"}},
	})
	testutil.FailErr(t, "create project", err)
	roots := project.RootRefsFrom(created)

	approvals, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global-approvals.yaml"))
	testutil.FailErr(t, "new approval store", err)

	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()})
	kicks := &kick.KickEngine{}
	kicks.SetPromptEngine(engine)
	anchorReg, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "load anchor registry", err)
	bus := anchor.NewBus(kicks)
	bus.SetSessions(testutil.ChatSession)
	bus.SetRegistry(anchorReg)

	sess := &api.Session{
		ID:              "sess-overlay",
		ProjectID:       created.ID,
		WorkspaceRootID: created.Roots[0].ID,
		WorkspacePath:   projectDir,
		Status:          api.SessionStatusIdle,
	}
	sessions := &detachSessions{sessions: []*api.Session{sess}}
	svc := New(sessions, nil, nil, nil, nil, nil, nil)
	svc.SetAnchors(bus)

	workspace := sessionscope.New(nil)
	workspace.SetProjects(reg)
	prof := profiles.New(sessions, &sessioncatalog.Service{}, workspace)
	prof.SetProjects(reg)
	prof.SetApprovals(approvals)
	prof.SetPostureObserver(svc.ObserveSessionPosture)
	prof.SetExternalObserver(svc.ObserveSessionCommandExternal)
	externalHidden := false
	prof.SetCommandExternalHidden(func() bool { return externalHidden })

	renderPrompt := func(surface prompts.AgentPromptSurface) bool {
		profilesList, err := sandbox.LoadToolProfiles()
		testutil.FailErr(t, "load tool profiles", err)
		reader, err := prompts.NewReader(prompts.HostFacts{
			Profiles:              profilesList,
			RootCount:             len(roots),
			ReviewsConfinedWrites: surface.Posture.ReviewsConfinedWrites(),
			CommandExternalHidden: surface.CommandExternalHidden,
			SessionMode:           "agent",
		}, prompts.TurnProjection{
			ProfileID: "implement",
			Declared:  true,
		})
		testutil.FailErr(t, "new reader", err)
		occ := prompts.AgentPromptSurfaceTemplateVars(surface)
		prompts.MergeWorkspaceRootsVars(occ, roots, created.Roots[0].ID)
		vars, err := prompts.Vars(reader, occ)
		testutil.FailErr(t, "vars", err)
		_, err = engine.Render(ctx, "partials/command-surface.md", vars)
		testutil.FailErr(t, "render command-surface", err)
		return vars["reviews_confined_writes"] == true
	}

	// Turn 1: device posture is balanced and no repository overlay exists.
	compiled1, err := prof.CompileMachine(ctx, sess, "implement")
	testutil.FailErr(t, "build the prompt", err)
	surface1 := compiled1.Surface
	if surface1.Posture != gate.PostureBalanced {
		t.Fatalf("turn 1 posture = %q want balanced", surface1.Posture)
	}
	if renderPrompt(surface1) {
		t.Fatal("balanced posture published the strict write-review fact")
	}
	if _, ok := kicks.PeekPendingKickID(sess.ID); ok {
		t.Fatal("initial turn queued a posture change notice")
	}

	// Repository .paintedwolf/approvals.yaml tightens the project to strict.
	overlayPath := filepath.Join(projectDir, ".paintedwolf", "approvals.yaml")
	testutil.FailErr(t, "mkdir .paintedwolf", os.MkdirAll(filepath.Dir(overlayPath), 0o755))
	testutil.FailErr(t, "write repository approvals.yaml", os.WriteFile(overlayPath, []byte("approval_posture: strict\n"), 0o600))

	// Turn 2: effective posture reads strict from the repository overlay, updates prompt copy, and queues one notice.
	compiled2, err := prof.CompileMachine(ctx, sess, "implement")
	testutil.FailErr(t, "build the prompt", err)
	surface2 := compiled2.Surface
	if surface2.Posture != gate.PostureStrict {
		t.Fatalf("turn 2 posture = %q want strict", surface2.Posture)
	}
	if !renderPrompt(surface2) {
		t.Fatal("strict posture omitted the confined write-review fact")
	}
	if got := kicks.TakePendingKickIDUnless(sess.ID, nil); got != "coordinator-posture-changed" {
		t.Fatalf("pending kick after overlay tightening = %q want coordinator-posture-changed", got)
	}
	notice, lease, ok, err := kicks.RenderPendingNudge(ctx, sess.ID, kick.CoordinatorKickRenderContext{Reader: postureReader(t, true, false)})
	testutil.FailErr(t, "render overlay tightening notice", err)
	if !ok || strings.TrimSpace(notice) == "" {
		t.Fatalf("overlay tightening notice = %q (ok=%v)", notice, ok)
	}
	kicks.AckPendingNudge(sess.ID, lease)

	// Turn 3: hiding the external selector queues project.posture.changed; reverting before consumption drops it.
	externalHidden = true
	if _, err := prof.CompileMachine(ctx, sess, "implement"); err != nil {
		testutil.FailErr(t, "prof.CompileMachine failed", err)
	}
	if got := kicks.TakePendingKickIDUnless(sess.ID, nil); got != "coordinator-posture-changed" {
		t.Fatalf("pending kick after external hidden = %q want coordinator-posture-changed", got)
	}
	extNotice, extLease, ok, err := kicks.RenderPendingNudge(ctx, sess.ID, kick.CoordinatorKickRenderContext{Reader: postureReader(t, true, true)})
	testutil.FailErr(t, "render external hidden notice", err)
	if !ok || extNotice == notice || !strings.Contains(extNotice, "`external`") {
		t.Fatalf("external hidden notice = %q (ok=%v)", extNotice, ok)
	}
	kicks.AckPendingNudge(sess.ID, extLease)

	// Toggle true -> false -> true before consumption drops the no-op notice.
	externalHidden = false
	if _, err := prof.CompileMachine(ctx, sess, "implement"); err != nil {
		testutil.FailErr(t, "prof.CompileMachine failed", err)
	}
	externalHidden = true
	if _, err := prof.CompileMachine(ctx, sess, "implement"); err != nil {
		testutil.FailErr(t, "prof.CompileMachine failed", err)
	}
	if _, ok := kicks.PeekPendingKickID(sess.ID); ok {
		t.Fatal("reverted external selector visibility left a pending notice")
	}
}

// newRootsKickHarness builds a service with one idle session of proj and the
// real kick engine, so notices can be rendered as the coordinator sees them.
func newRootsKickHarness(t *testing.T, projectID, rootID string) (*Service, *kick.KickEngine, *projectroot.History) {
	t.Helper()
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()})
	kicks := &kick.KickEngine{}
	kicks.SetPromptEngine(engine)
	anchorReg, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "load anchor registry", err)
	bus := anchor.NewBus(kicks)
	bus.SetSessions(testutil.ChatSession)
	bus.SetRegistry(anchorReg)

	var history projectroot.History
	sessions := &detachSessions{sessions: []*api.Session{
		{ID: "sess-1", ProjectID: projectID, WorkspaceRootID: rootID, Status: api.SessionStatusIdle},
	}}
	svc := New(sessions, nil, nil, nil, nil, nil, nil)
	svc.SetAnchors(bus)
	svc.SetRootHistory(&history)
	return svc, kicks, &history
}

// WR04: a host path move under an unchanged id and label records history but
// notifies nothing, because the model-visible (id, label) set is unchanged.
func TestEnqueueRootsChangedKickSkipsPathOnlyMove(t *testing.T) {
	ctx := t.Context()
	reg := projecttest.NewRegistry(t)
	apiDir, webDir := t.TempDir(), t.TempDir()
	created, err := reg.Create(ctx, project.CreateParams{
		Roots: []project.AttachRootParams{{Path: apiDir, Label: "api"}, {Path: webDir, Label: "web"}},
	})
	testutil.FailErr(t, "create project", err)
	svc, kicks, history := newRootsKickHarness(t, created.ID, created.Roots[1].ID)

	movedParent := t.TempDir()
	movedWebDir := filepath.Join(movedParent, "web")
	testutil.FailErr(t, "move web dir", os.Rename(webDir, movedWebDir))
	before := project.RootRefsFrom(created)
	after := append([]projectroot.RootRef(nil), before...)
	for i := range after {
		if after[i].ID == created.Roots[1].ID {
			after[i].Path = movedWebDir
		}
	}
	svc.EnqueueRootsChangedKick(ctx, created.ID, before, after)

	if _, ok := kicks.PeekPendingKickID("sess-1"); ok {
		t.Fatal("path-only move queued a roots changed kick")
	}
	if r, stale := history.View(created.ID).StalePath(after, webDir); !stale || r.Reason != projectroot.RootMoved {
		t.Fatalf("move retirement = %+v,%v", r, stale)
	}
}

// WR04: renaming the session's active root kicks with the rename row and the
// session folder change, both label-only.
func TestEnqueueRootsChangedKickNamesSessionFolderRename(t *testing.T) {
	ctx := t.Context()
	reg := projecttest.NewRegistry(t)
	apiDir, webDir := t.TempDir(), t.TempDir()
	created, err := reg.Create(ctx, project.CreateParams{
		Roots: []project.AttachRootParams{{Path: apiDir, Label: "api"}, {Path: webDir, Label: "web"}},
	})
	testutil.FailErr(t, "create project", err)
	svc, kicks, _ := newRootsKickHarness(t, created.ID, created.Roots[1].ID)

	siteLabel := "site"
	renamed, err := reg.PatchRoot(ctx, created.ID, created.Roots[1].ID, project.PatchRootParams{Label: &siteLabel})
	testutil.FailErr(t, "rename web", err)
	svc.EnqueueRootsChangedKick(ctx, created.ID, project.RootRefsFrom(renamed.Before), project.RootRefsFrom(renamed.After))

	if got := kicks.TakePendingKickIDUnless("sess-1", nil); got != "coordinator-roots-changed" {
		t.Fatalf("rename pending kick = %q", got)
	}
	text, lease, ok, err := kicks.RenderPendingNudge(ctx, "sess-1", kick.CoordinatorKickRenderContext{Reader: postureReader(t, false, false)})
	testutil.FailErr(t, "render rename nudge", err)
	if !ok {
		t.Fatal("expected rendered rename nudge")
	}
	kicks.AckPendingNudge("sess-1", lease)
	for _, want := range []string{
		"renamed $web → $site",
		"Your session folder changed to $site.",
		"• $site (session folder)",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("rename notice missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "/abs/") || strings.Contains(text, webDir) {
		t.Fatalf("rename notice leaked a host path:\n%s", text)
	}
}

// WR04: detaching the session's active root kicks with the removal and the
// primary fallback as the session folder.
func TestEnqueueRootsChangedKickSessionFolderFallsBackAfterDetach(t *testing.T) {
	ctx := t.Context()
	reg := projecttest.NewRegistry(t)
	apiDir, webDir := t.TempDir(), t.TempDir()
	created, err := reg.Create(ctx, project.CreateParams{
		Roots: []project.AttachRootParams{{Path: apiDir, Label: "api"}, {Path: webDir, Label: "web"}},
	})
	testutil.FailErr(t, "create project", err)
	svc, kicks, _ := newRootsKickHarness(t, created.ID, created.Roots[1].ID)

	detached, err := reg.DetachRoot(ctx, created.ID, created.Roots[1].ID)
	testutil.FailErr(t, "detach web", err)
	afterRefs := project.RootRefsFrom(detached.After)
	svc.ReassignSessionsAfterRootDetach(ctx, created.ID, created.Roots[1].ID, afterRefs)
	svc.EnqueueRootsChangedKick(ctx, created.ID, project.RootRefsFrom(detached.Before), afterRefs)

	if got := kicks.TakePendingKickIDUnless("sess-1", nil); got != "coordinator-roots-changed" {
		t.Fatalf("detach pending kick = %q", got)
	}
	text, lease, ok, err := kicks.RenderPendingNudge(ctx, "sess-1", kick.CoordinatorKickRenderContext{Reader: postureReader(t, false, false)})
	testutil.FailErr(t, "render detach nudge", err)
	if !ok {
		t.Fatal("expected rendered detach nudge")
	}
	kicks.AckPendingNudge("sess-1", lease)
	if !strings.Contains(text, "removed $web") || !strings.Contains(text, "Your session folder changed to $api.") {
		t.Fatalf("detach notice missing removal or fallback folder:\n%s", text)
	}
	if strings.Contains(text, "(session folder)") {
		t.Fatalf("detached root must not carry the session folder marker:\n%s", text)
	}
}

func TestPostureAndExternalChangeNoticeSurvivesEitherOrder(t *testing.T) {
	ctx := t.Context()
	for _, order := range []string{"external_first", "posture_first"} {
		t.Run(order, func(t *testing.T) {
			svc, kicks, _ := newRootsKickHarness(t, "proj-1", "root-1")
			// Establish baseline observations.
			svc.ObserveSessionPosture(ctx, "sess-1", gate.PostureBalanced)
			svc.ObserveSessionCommandExternal(ctx, "sess-1", gate.PostureBalanced, false)

			if order == "external_first" {
				svc.ObserveSessionCommandExternal(ctx, "sess-1", gate.PostureBalanced, true)
				svc.ObserveSessionPosture(ctx, "sess-1", gate.PostureStrict)
				// Revert external access; review posture is still changed so the notice must survive.
				svc.ObserveSessionCommandExternal(ctx, "sess-1", gate.PostureStrict, false)
			} else {
				svc.ObserveSessionPosture(ctx, "sess-1", gate.PostureStrict)
				svc.ObserveSessionCommandExternal(ctx, "sess-1", gate.PostureStrict, true)
				// Revert review posture; external access is still changed so the notice must survive.
				svc.ObserveSessionPosture(ctx, "sess-1", gate.PostureBalanced)
			}
			if got := kicks.TakePendingKickIDUnless("sess-1", nil); got != "coordinator-posture-changed" {
				t.Fatalf("%s: pending kick = %q, want coordinator-posture-changed", order, got)
			}
		})
	}
}

// WR04: draft promotion relabels @Draft to the destination folder basename
// and kicks sessions through the registry observer wired by SetProjects.
func TestPromotionCommitEnqueuesRootsChangedKick(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	ctx := t.Context()
	reg := projecttest.NewRegistry(t)
	created, err := reg.Create(ctx, project.CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	svc, kicks, _ := newRootsKickHarness(t, created.ID, created.Roots[0].ID)
	svc.SetProjects(reg)

	destination := filepath.Join(t.TempDir(), "promoted-app")
	testutil.FailErr(t, "create destination", os.MkdirAll(destination, 0o755))
	promoter := project.NewPromotionEngine(reg, nil)
	if _, err := promoter.Create(ctx, created.ID, destination, false); err != nil {
		testutil.FailErr(t, "create promotion", err)
	}
	if _, err := promoter.Run(ctx, created.ID); err != nil {
		testutil.FailErr(t, "run promotion", err)
	}

	if got := kicks.TakePendingKickIDUnless("sess-1", nil); got != "coordinator-roots-changed" {
		t.Fatalf("promotion pending kick = %q", got)
	}
	text, lease, ok, err := kicks.RenderPendingNudge(ctx, "sess-1", kick.CoordinatorKickRenderContext{Reader: postureReader(t, false, false)})
	testutil.FailErr(t, "render promotion nudge", err)
	if !ok {
		t.Fatal("expected rendered promotion nudge")
	}
	kicks.AckPendingNudge("sess-1", lease)
	for _, want := range []string{
		"renamed $draft (Draft) → $promoted_app (promoted-app)",
		"Your session folder changed to $promoted_app (promoted-app).",
		"• $promoted_app — promoted-app (session folder)",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("promotion notice missing %q:\n%s", want, text)
		}
	}
}

// postureReader is a declared coordinator request under the given posture facts.
func postureReader(t *testing.T, reviewsConfinedWrites, externalHidden bool) prompts.Reader {
	t.Helper()
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	reader, err := prompts.NewReader(prompts.HostFacts{Profiles: profiles, RootCount: 1, WebSearch: true, ReviewsConfinedWrites: reviewsConfinedWrites, CommandExternalHidden: externalHidden, SessionMode: "agent"},
		prompts.TurnProjection{ProfileID: prompts.CoordinatorProfileID, SurfaceID: "implement_investigate", Declared: true})
	testutil.FailErr(t, "reader", err)
	return reader
}

// A chat whose prompt does not show the folders gets a change saved at once, and
// queued only if it cannot be saved. The record of a removal keeps its own.
func TestAChatWithoutFoldersInItsPromptGetsTheChangeSaved(t *testing.T) {
	before := []projectroot.RootRef{{ID: "one", Label: "api", Variable: "api", IsPrimary: true}, {ID: "two", Label: "web", Variable: "web"}}
	after := before[:1]
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()})
	registry, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "load anchor registry", err)
	failed := errors.New("failed")
	for name, tc := range map[string]struct {
		lists               bool
		readErr, saveErr    error
		removal             bool
		wantSaved, wantKept bool
	}{
		"shown in the prompt":        {lists: true, wantKept: true},
		"not in the prompt":          {wantSaved: true},
		"prompt cannot be read":      {readErr: failed, wantSaved: true},
		"notice cannot be saved":     {saveErr: failed, wantSaved: true, wantKept: true},
		"removal, shown":             {removal: true, lists: true},
		"removal, not in the prompt": {removal: true},
	} {
		t.Run(name, func(t *testing.T) {
			kicks := &kick.KickEngine{}
			kicks.SetPromptEngine(engine)
			bus := anchor.NewBus(kicks)
			bus.SetRegistry(registry)
			sessions := &detachSessions{sessions: []*api.Session{{ID: "chat", ProjectID: "project", WorkspaceRootID: "one"}}}
			actions := &detachActions{sessions: sessions, noticeErr: map[string]error{"chat": tc.saveErr}}
			svc := New(sessions, nil, nil, nil, nil, nil, nil)
			svc.SetAnchors(bus)
			svc.SetNotices(actions)
			svc.SetFolderLists(func(context.Context, *api.Session) (bool, error) { return tc.lists, tc.readErr })
			change := svc.EnqueueRootsChangedKick
			if tc.removal {
				change = svc.QueueFolderRemoval
			}
			change(t.Context(), "project", before, after)
			_, kept := kicks.PeekPendingKickID("chat")
			if saved := len(actions.notices) == 1 && actions.notices[0].id == anchor.ProjectRootsChanged; saved != tc.wantSaved || kept != tc.wantKept {
				t.Fatalf("saved = %+v and queued = %v; want %v and %v", actions.notices, kept, tc.wantSaved, tc.wantKept)
			}
		})
	}
}

// A prompt can stop to show the folders between two changes. Each change is
// then told once, and none is lost.
func TestASavedFolderChangeTakesTheWaitingOneWithIt(t *testing.T) {
	registry, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "load anchor registry", err)
	kicks := &kick.KickEngine{}
	kicks.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()}))
	bus := anchor.NewBus(kicks)
	bus.SetRegistry(registry)
	sessions := &detachSessions{sessions: []*api.Session{{ID: "chat", ProjectID: "project", WorkspaceRootID: "one"}}}
	actions := &detachActions{sessions: sessions}
	svc := New(sessions, nil, nil, nil, nil, nil, nil)
	svc.SetAnchors(bus)
	svc.SetNotices(actions)
	lists := true
	svc.SetFolderLists(func(context.Context, *api.Session) (bool, error) { return lists, nil })
	folders := []projectroot.RootRef{{ID: "one", Label: "api", Variable: "api", IsPrimary: true}, {ID: "two", Label: "web", Variable: "web"}, {ID: "three", Label: "docs", Variable: "docs"}, {ID: "four", Label: "cli", Variable: "cli"}}

	svc.EnqueueRootsChangedKick(t.Context(), "project", folders[:1], folders[:2])
	lists = false
	svc.EnqueueRootsChangedKick(t.Context(), "project", folders[:2], folders[:3])
	if _, waits := kicks.PeekPendingKickID("chat"); waits || len(actions.notices) != 1 || actions.notices[0].items != 2 {
		t.Fatalf("saved = %+v, still queued = %v; want both changes saved and none queued", actions.notices, waits)
	}
	svc.EnqueueRootsChangedKick(t.Context(), "project", folders[:3], folders)
	if len(actions.notices) != 2 || actions.notices[1].items != 1 {
		t.Fatalf("saved = %+v, want only the newest change in the second", actions.notices)
	}
}

// The record tells a chat of a removal, so a notice that waits for the chat
// drops the removed folder and keeps the rest.
func TestAWaitingNoticeLeavesARemovedFolderToTheRecord(t *testing.T) {
	registry, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "load anchor registry", err)
	main := projectroot.RootRef{ID: "one", Label: "api", Variable: "api", IsPrimary: true}
	web, docs := projectroot.RootRef{ID: "two", Label: "web", Variable: "web"}, projectroot.RootRef{ID: "three", Label: "docs", Variable: "docs"}
	for name, tc := range map[string]struct {
		added    []projectroot.RootRef
		wantKept bool
	}{
		"added and removed": {added: []projectroot.RootRef{main, web}},
		"another was added": {added: []projectroot.RootRef{main, web, docs}, wantKept: true},
	} {
		t.Run(name, func(t *testing.T) {
			kicks := &kick.KickEngine{}
			kicks.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()}))
			bus := anchor.NewBus(kicks)
			bus.SetRegistry(registry)
			svc := New(&detachSessions{sessions: []*api.Session{{ID: "chat", ProjectID: "project", WorkspaceRootID: "one"}}}, nil, nil, nil, nil, nil, nil)
			svc.SetAnchors(bus)
			svc.EnqueueRootsChangedKick(t.Context(), "project", []projectroot.RootRef{main}, tc.added)
			if _, kept := kicks.PeekPendingKickID("chat"); !kept {
				t.Fatal("the added folder queued no notice")
			}
			after := slices.DeleteFunc(slices.Clone(tc.added), func(root projectroot.RootRef) bool { return root.ID == web.ID })
			svc.QueueFolderRemoval(t.Context(), "project", tc.added, after)
			if _, kept := kicks.PeekPendingKickID("chat"); kept != tc.wantKept {
				t.Fatalf("notice still waits = %v, want %v", kept, tc.wantKept)
			}
		})
	}
}
