package sessionadmin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/apitestdeps"
	"github.com/lycaon/lycaon/internal/toolcontract"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestDatabaseListAndReviewRequireOwner(t *testing.T) {
	ctx := t.Context()
	deps := apitestdeps.Deps{}
	apitestdeps.Fill(t, &deps)
	p, err := projecttest.CreateWithRoot(ctx, deps.Projects, t.TempDir())
	testutil.FailErr(t, "create project", err)
	sess, err := deps.Store.Sessions.CreateWithStatus(ctx, wire.CreateSessionRequest{ProjectID: p.ID, Posture: wire.SessionPostureBuild}, p.ID, wire.SessionStatusIdle)
	testutil.FailErr(t, "create chat", err)
	if sess.OwnerPersonID == "" {
		t.Fatal("missing fixture person")
	}
	s := Lifecycle{SessionStore: deps.Store.Sessions, Sessions: deps.Sessions, responses: &httpio.Responder{Logger: slog.New(slog.DiscardHandler)}}
	router := chi.NewRouter()
	router.Get("/v1/sessions/{id}/databases", s.HandleListSessionDatabases)
	router.Post("/v1/sessions/{id}/databases/review", s.HandleReviewSessionDatabase)
	for _, actor := range []string{"other", sess.OwnerPersonID} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			url := "/v1/sessions/" + sess.ID + "/databases"
			if method == http.MethodPost {
				url += "/review"
			}
			r := httptest.NewRequest(method, url, strings.NewReader(`{"action":"apply","proposal_id":"forged"}`))
			r.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, r.WithContext(people.WithCaller(ctx, people.Person{ID: actor, Role: "owner"})))
			if actor != sess.OwnerPersonID {
				assertSessionRefusal(t, rec, wire.ApiErrorCodeSessionNotFound)
				continue
			}
			if method == http.MethodPost {
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("forged review: status=%d body=%s", rec.Code, rec.Body.String())
				}
				continue
			}
			var got wire.SessionDatabases
			testutil.FailErr(t, "decode", json.Unmarshal(rec.Body.Bytes(), &got))
			if rec.Code != http.StatusOK || got.Entries == nil || len(got.Entries) != 0 || rec.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("unexpected empty list %d %s", rec.Code, rec.Body.String())
			}
		}
	}
	var row wire.SessionDatabase
	var review wire.DatabaseReviewResult
	for _, dst := range []any{&row, &review} {
		b, err := json.Marshal(dst)
		testutil.FailErr(t, "encode wire", err)
		testutil.FailErr(t, "decode wire", json.Unmarshal(b, dst))
	}
	if row.Plans == nil || review.Changes == nil {
		t.Fatal("required empty collections serialized as null")
	}
}

func TestDatabaseReviewDisclosesOnlyTableEffects(t *testing.T) {
	ctx := t.Context()
	dir := workspace.NewDirectory(filepath.Join(t.TempDir(), "session"), nil)
	defer dir.Close()
	scope := workspace.Scope{Project: "project", Session: "chat", Actor: "owner"}
	frame, err := dir.Capture(ctx, &reviewRegistry{scope: scope}, scope)
	testutil.FailErr(t, "capture", err)
	entry := frame.Entries()[0]
	write := shell.Write{RootID: entry.Key, SQL: "UPDATE work SET x=:secret_binding WHERE value='secret_literal'", Digest: "opaque", Generation: 3, Objects: []string{"work"}, Parameters: map[string]any{":secret_binding": "secret_value"}, PriorRows: map[string]int64{"work": 6}, Effects: map[string]schema.WriteEffect{"work": schema.EffectUpdateFiltered}, Destructive: true}
	if err := frame.WriteGate(entry, nil, nil).Admit(ctx, write); err == nil {
		t.Fatal("unreviewed change")
	}
	requests, err := frame.PendingWrites(ctx, entry, 3, nil)
	if err != nil || len(requests) != 1 {
		t.Fatal("challenge", err)
	}
	c := requests[0]
	plan, err := databaseReviewer{decides: true}.writePlan(ctx, c, workspace.ReviewAwaitingApproval)
	testutil.FailErr(t, "plan", err)
	if plan.Reason != "" || plan.Generation != 3 || plan.ParameterCount != 1 || len(plan.Impacts) != 1 || plan.Impacts[0].ExistingRows != 6 || plan.Impacts[0].Effect != string(schema.EffectUpdateFiltered) || plan.Impacts[0].Table != "work" {
		t.Fatal("review scope", plan)
	}
	_, failure := frame.DecideWrite(ctx, entry, 4, c.ID, c.Digest, true, nil)
	if failure == nil {
		t.Fatal("stale generation")
	}
	for _, out := range []any{wire.SessionDatabases{Entries: []wire.SessionDatabase{{Plans: []wire.DatabasePlan{plan}}}}, wire.DatabaseReviewResult{Plan: plan}, failure.Error()} {
		b, err := json.Marshal(out)
		testutil.FailErr(t, "review wire", err)
		if strings.Contains(string(b), "secret_") || strings.Contains(string(b), "UPDATE work") {
			t.Fatal("sensitive review wire")
		}
	}
}

// An empty list says that nothing waits, so a failed read must not produce one.
func TestDatabaseListReportsFailedRead(t *testing.T) {
	ctx := t.Context()
	dir := workspace.NewDirectory(filepath.Join(t.TempDir(), "session"), nil)
	defer dir.Close()
	registry := &reviewRegistry{scope: workspace.Scope{Project: "project", Session: "chat", Actor: "owner"}}
	frame, err := dir.Capture(ctx, registry, registry.scope)
	testutil.FailErr(t, "capture", err)
	entry := frame.Entries()[0]
	write := shell.Write{RootID: entry.Key, Digest: "opaque", Objects: []string{"work"}, Effects: map[string]schema.WriteEffect{"work": schema.EffectDeleteAll}, Destructive: true}
	if err := frame.WriteGate(entry, nil, nil).Admit(ctx, write); err == nil {
		t.Fatal("unreviewed change")
	}
	budget, err := databaseBudget()
	testutil.FailErr(t, "budget", err)
	open := func() (*workspace.Frame, error) { return dir.Capture(ctx, registry, registry.scope) }
	registry.failure = errors.New("project store busy")
	if out, err := listDatabases(ctx, frame, open, budget, databaseReviewer{decides: true}); !errors.Is(err, registry.failure) || len(out.Entries) != 0 {
		t.Fatal("failed read listed as empty", out, err)
	}
	registry.failure = nil
	out, err := listDatabases(ctx, frame, open, budget, databaseReviewer{decides: true})
	if err != nil || len(out.Entries) != 1 || len(out.Entries[0].Plans) != 1 || len(out.Coverage.Gaps) != 0 {
		t.Fatal("lost waiting approval", out, err)
	}
	registry.hidden = true
	if out, err := listDatabases(ctx, frame, open, budget, databaseReviewer{decides: true}); err != nil || len(out.Entries)+len(out.Coverage.Gaps) != 0 {
		t.Fatal("withdrawn database blocked the list", out, err)
	}
}

type reviewRegistry struct {
	scope   workspace.Scope
	hidden  bool
	failure error
}

func (r *reviewRegistry) WithInventory(_ context.Context, fn func(workspace.Inventory) error) error {
	if r.failure != nil {
		return r.failure
	}
	return fn(workspace.Inventory{Scope: r.scope, Roots: []workspace.Root{{ID: "one", Label: "Root", Visible: !r.hidden, Authority: "scope"}}})
}

func newStagedReviewTestWrite(
	t *testing.T,
	sessCtx context.Context,
	frame *workspace.Frame,
	entry, peer workspace.Entry,
	reviewDigest string,
) shell.Write {
	t.Helper()
	budget, err := databaseBudget()
	testutil.FailErr(t, "database budget", err)
	in, err := frame.ReviewOperand(entry, budget, false)
	testutil.FailErr(t, "review operand", err)
	meta, err := shell.Inspect(sessCtx, in)
	testutil.FailErr(t, "inspect primary", err)
	peerIn, err := frame.ReviewOperand(peer, budget, false)
	testutil.FailErr(t, "peer review operand", err)
	peerMeta, err := shell.Inspect(sessCtx, peerIn)
	testutil.FailErr(t, "inspect peer", err)
	return shell.Write{
		RootID:        entry.Key,
		Digest:        reviewDigest,
		Generation:    meta.Generation,
		Objects:       []string{"docs"},
		PriorRows:     map[string]int64{"docs": 2},
		ResultingRows: map[string]int64{"docs": 1},
		Effects:       map[string]schema.WriteEffect{"docs": schema.EffectUpdate},
		Destructive:   true,
		Peers:         map[string]int64{peer.Key: peerMeta.Generation},
		Review: &shell.StagedReviewRecord{
			RootID:          entry.Key,
			BaseGeneration:  meta.Generation,
			InvocationBases: map[string]int64{entry.Key: meta.Generation, peer.Key: peerMeta.Generation},
			Objects:         []string{"docs"},
			Effects:         map[string]string{"docs": "update"},
			PriorRows:       map[string]int64{"docs": 2},
			ResultingRows:   map[string]int64{"docs": 1},
			Destructive:     true,
			Digest:          reviewDigest,
			ScreenedCount:   2,
			Sample: []shell.ReviewSampleTable{{
				Table:       "docs",
				Columns:     []string{"id", "body"},
				Rows:        [][]any{{int64(1), "[REDACTED]"}},
				TotalRows:   1,
				SampledRows: 1,
			}},
			FileChanges: []shell.ReviewFileChange{{
				Op: "write", RootID: entry.RootID(), Path: "out.txt", Before: "old\n", After: "[REDACTED]\n", BeforeBytes: 4, AfterBytes: 12,
			}},
		},
	}
}

// reviewedDatabases opens the databases of a build session with two folders.
func reviewedDatabases(t *testing.T) (apitestdeps.Deps, *wire.Session, *workspace.Frame, http.Handler) {
	t.Helper()
	ctx := t.Context()
	deps := apitestdeps.Deps{}
	apitestdeps.Fill(t, &deps)
	p, err := deps.Projects.Create(ctx, project.CreateParams{
		Roots: []project.AttachRootParams{{Path: t.TempDir()}, {Path: t.TempDir()}},
	})
	testutil.FailErr(t, "create multi-root project", err)
	sess, err := deps.Store.Sessions.CreateWithStatus(ctx, wire.CreateSessionRequest{ProjectID: p.ID, Posture: wire.SessionPostureBuild}, p.ID, wire.SessionStatusIdle)
	testutil.FailErr(t, "create session", err)

	s := Lifecycle{SessionStore: deps.Store.Sessions, Sessions: deps.Sessions, responses: &httpio.Responder{Logger: slog.New(slog.DiscardHandler)}}
	router := chi.NewRouter()
	router.Get("/v1/sessions/{id}/databases", s.HandleListSessionDatabases)
	router.Post("/v1/sessions/{id}/databases/review", s.HandleReviewSessionDatabase)

	profile, err := deps.Sessions.Profiles.PromptToolProfile(ctx, sess)
	testutil.FailErr(t, "resolve profile", err)
	folders := scratch.New(t.TempDir())
	folders.BindNames(deps.Store.Sessions)
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{{ID: profile, Tools: map[string]bool{"command": true, "python": true}, CommandEffects: toolcontract.AllCommandEffects()}})
	testutil.FailErr(t, "bind databases", deps.Sessions.Workspace.BindDatabases(ctx, folders, boundary))
	t.Cleanup(func() { testutil.FailErr(t, "close database views", deps.Sessions.Workspace.CloseDatabases()) })
	sessCtx := sandbox.WithSessionID(ctx, sess.ID)
	frame, err := deps.Sessions.Workspace.DatabaseFrame(sessCtx, sess, profile)
	testutil.FailErr(t, "read databases", err)
	if frame == nil || len(frame.Entries()) < 2 {
		t.Fatalf("expected live multi-root database frame, got %v", frame)
	}
	return deps, sess, frame, router
}

func TestStagedReviewRecipientFlowAndAuthorization(t *testing.T) {
	_, sess, frame, router := reviewedDatabases(t)
	ctx := t.Context()
	sessCtx := sandbox.WithSessionID(ctx, sess.ID)
	entry, peer := frame.Entries()[0], frame.Entries()[1]

	const rawSecret = "ghp_Kg5FiiXSE4tj3gDONnze6GMypjsxsCu09Aq3"
	const reviewDigest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	stagedWrite := newStagedReviewTestWrite(t, sessCtx, frame, entry, peer, reviewDigest)

	admitErr := frame.WriteGate(entry, []string{"python"}, nil).Admit(sessCtx, stagedWrite)
	if !errors.Is(admitErr, shell.ErrReviewPending) {
		t.Fatalf("first destructive admit = %v, want ErrReviewPending", admitErr)
	}

	// Unauthorized recipient cannot list or act on the review.
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		url := "/v1/sessions/" + sess.ID + "/databases"
		body := ""
		if method == http.MethodPost {
			url += "/review"
			body = `{"root_id":"` + entry.RootID() + `","proposal_id":"` + reviewDigest + `","digest":"` + reviewDigest + `","action":"authorize"}`
		}
		req := httptest.NewRequest(method, url, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req.WithContext(people.WithCaller(ctx, people.Person{ID: "unauthorized-user", Role: "owner"})))
		assertSessionRefusal(t, rec, wire.ApiErrorCodeSessionNotFound)
		if strings.Contains(rec.Body.String(), "out.txt") || strings.Contains(rec.Body.String(), reviewDigest) || strings.Contains(rec.Body.String(), rawSecret) {
			t.Fatalf("unauthorized %s leaked review data: %s", method, rec.Body.String())
		}
	}

	listAsOwner := func() wire.DatabasePlan {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/databases", nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req.WithContext(people.WithCaller(ctx, people.Person{ID: sess.OwnerPersonID, Role: "owner"})))
		if rec.Code != http.StatusOK {
			t.Fatalf("owner list status=%d body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), rawSecret) {
			t.Fatalf("owner list leaked raw secret: %s", rec.Body.String())
		}
		var out wire.SessionDatabases
		testutil.FailErr(t, "decode owner list", json.Unmarshal(rec.Body.Bytes(), &out))
		for _, db := range out.Entries {
			if db.RootID == entry.RootID() && len(db.Plans) > 0 {
				return db.Plans[0]
			}
		}
		return wire.DatabasePlan{}
	}

	reviewAsOwner := func(proposalID, digest, action string) wire.DatabaseReviewResult {
		t.Helper()
		payload, err := json.Marshal(wire.DatabaseReviewRequest{
			RootID: entry.RootID(), ProposalID: proposalID, Digest: digest, Action: action,
		})
		testutil.FailErr(t, "marshal review request", err)
		req := httptest.NewRequest(http.MethodPost, "/v1/sessions/"+sess.ID+"/databases/review", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req.WithContext(people.WithCaller(ctx, people.Person{ID: sess.OwnerPersonID, Role: "owner"})))
		if rec.Code != http.StatusOK {
			t.Fatalf("owner review %s status=%d body=%s", action, rec.Code, rec.Body.String())
		}
		var out wire.DatabaseReviewResult
		testutil.FailErr(t, "decode review result", json.Unmarshal(rec.Body.Bytes(), &out))
		return out
	}

	plan := listAsOwner()
	if plan.ProposalID == "" || plan.State != "awaiting_approval" || plan.Files != 1 {
		t.Fatalf("unexpected pending plan: %+v", plan)
	}
	if len(plan.Impacts) != 1 || plan.Impacts[0].ExistingRows != 2 || plan.Impacts[0].ResultingRows != 1 {
		t.Fatalf("expected existing=2 resulting=1 impact, got %+v", plan.Impacts)
	}
	if plan.Review.Digest != reviewDigest || plan.Review.ScreenedCount != 2 || len(plan.Review.Sample) != 1 || len(plan.Review.FileChanges) != 1 || plan.Review.FileChanges[0].Before != "old\n" || plan.Review.FileChanges[0].After != "[REDACTED]\n" || len(plan.Review.InvocationBases) != 2 {
		t.Fatalf("owner review missing screened details/files/root bindings: %+v", plan.Review)
	}

	// Decline removes the pending challenge; retrying posts a fresh pending challenge.
	declined := reviewAsOwner(plan.ProposalID, plan.Digest, "decline")
	if declined.Plan.State != "declined" || declined.Plan.Review.Digest != reviewDigest {
		t.Fatalf("unexpected declined result: %+v", declined)
	}
	if afterDecline := listAsOwner(); afterDecline.ProposalID != "" {
		t.Fatalf("expected no pending plans after decline, got %+v", afterDecline)
	}
	if err := frame.WriteGate(entry, []string{"python"}, nil).Admit(sessCtx, stagedWrite); !errors.Is(err, shell.ErrReviewPending) {
		t.Fatalf("retry after decline = %v, want ErrReviewPending", err)
	}

	// Authorize grants one matching retry and preserves the review on response.
	plan2 := listAsOwner()
	granted := reviewAsOwner(plan2.ProposalID, plan2.Digest, "authorize")
	if granted.Plan.State != "authorized" || granted.Plan.Review.Digest != reviewDigest || len(granted.Plan.Review.FileChanges) != 1 {
		t.Fatalf("unexpected authorized result: %+v", granted)
	}
	testutil.FailErr(t, "authorized matching retry", frame.WriteGate(entry, []string{"python"}, nil).Admit(sessCtx, stagedWrite))
	if err := frame.WriteGate(entry, []string{"python"}, nil).Admit(sessCtx, stagedWrite); !errors.Is(err, shell.ErrReviewPending) {
		t.Fatalf("second retry after single-use grant = %v, want ErrReviewPending", err)
	}

	// Non-destructive write is unnecessary and posts no challenge.
	nonDestructive := stagedWrite
	nonDestructive.Destructive = false
	nonDestructive.Digest = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	testutil.FailErr(t, "non-destructive write unnecessary", frame.WriteGate(entry, []string{"python"}, nil).Admit(sessCtx, nonDestructive))
}

// In every state, a reviewer is offered only what that state accepts: nothing
// in a chat that decides nothing, and no source change whose command is gone.
func TestReviewerIsOfferedOnlyWhatItMayDecide(t *testing.T) {
	offered := 0
	for _, state := range workspace.AllReviewStateValues() {
		none, err := databaseReviewer{}.actions(t.Context(), state, relation.Origin{})
		testutil.FailErr(t, "actions of a chat that asks", err)
		if len(none) != 0 {
			t.Errorf("%s: a chat that decides nothing is offered %v", state, none)
		}
		kept, err := databaseReviewer{decides: true}.actions(t.Context(), state, relation.Origin{})
		testutil.FailErr(t, "actions without the command", err)
		offered += len(kept)
		for _, action := range kept {
			if !state.Offers(workspace.ReviewAction(action)) || action == string(workspace.ActionInspect) || action == string(workspace.ActionApply) {
				t.Errorf("%s: offered %s without the command", state, action)
			}
		}
	}
	if offered == 0 {
		t.Fatal("no state offers an action that needs no command")
	}
}

func TestDatabasePlanNamesItsOperation(t *testing.T) {
	for want, intent := range map[string]relation.Intent{
		"rename":   {PlanID: "plan", Rename: []relation.Rename{{DefinitionID: "d", NewName: "n"}}},
		"retarget": {PlanID: "plan", Retarget: []relation.Retarget{{SiteID: "s"}}},
	} {
		plan, err := (databaseReviewer{}).sourcePlan(t.Context(), workspace.Review{Intent: intent, Digest: "digest"})
		testutil.FailErr(t, "sourcePlan", err)
		if plan.Operation != want || plan.ProposalID != "plan" || plan.Digest != "digest" {
			t.Fatalf("%s plan: %+v", want, plan)
		}
	}
}

func TestPersonCancelsStoredRename(t *testing.T) {
	deps, sess, frame, router := reviewedDatabases(t)
	ctx := sandbox.WithSessionID(t.Context(), sess.ID)
	deps.Sessions.ToolContext.SetSourceMutations(deps.SourceMutations)
	entry := frame.Entries()[0]
	budget, err := databaseBudget()
	testutil.FailErr(t, "budget", err)
	operand, err := frame.ReviewOperand(entry, budget, true)
	testutil.FailErr(t, "review operand", err)
	lease, err := operand.Broker.Open(ctx, operand.Args[0], false)
	testutil.FailErr(t, "open database", err)
	testutil.FailErr(t, "close database", lease.Close())
	reviews, err := frame.Reviews(entry.Key, budget, func(context.Context, relation.Intent) (relation.Preview, []string, error) {
		return relation.Preview{Digest: strings.Repeat("d", 64), Hunks: []relation.Hunk{{Path: "a.go", End: 1, Original: "X", Replacement: "Y", Digest: "source"}}}, []string{"v1"}, nil
	})
	testutil.FailErr(t, "reviews", err)
	in := relation.Intent{RootID: entry.Key, OperationID: "receipt", SnapshotID: "now", PreviewOnly: true, Rename: []relation.Rename{{DefinitionID: "x", NewName: "Y"}}}
	in.PlanID, _, err = in.Outbox()
	testutil.FailErr(t, "encode", err)
	left := reviews.Enqueue(ctx, []relation.Intent{in})
	testutil.FailErr(t, "store", left[in.PlanID])
	items, err := reviews.List(ctx)
	testutil.FailErr(t, "list", err)
	if len(items) != 1 || items[0].State != "ready" {
		t.Fatalf("stored requests %+v", items)
	}
	payload, err := json.Marshal(wire.DatabaseReviewRequest{RootID: entry.RootID(), ProposalID: in.PlanID, Digest: items[0].Digest, Action: "cancel"})
	testutil.FailErr(t, "encode request", err)
	req := httptest.NewRequest(http.MethodPost, "/v1/sessions/"+sess.ID+"/databases/review", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req.WithContext(people.WithCaller(ctx, people.Person{ID: sess.OwnerPersonID, Role: "owner"})))
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", rec.Code, rec.Body.String())
	}
	var out wire.DatabaseReviewResult
	testutil.FailErr(t, "decode", json.Unmarshal(rec.Body.Bytes(), &out))
	items, err = reviews.List(ctx)
	testutil.FailErr(t, "list again", err)
	if out.Plan.State != "canceled" || out.Plan.Operation != "rename" || len(items) != 1 || items[0].State != "canceled" {
		t.Fatalf("answer %+v, stored %+v", out.Plan, items)
	}
}
