package sessionadmin

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/apitestdeps"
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
	if err := frame.WriteGate(entry, nil, nil).WithOrigin(relation.Origin{SessionID: "chat", MessageID: "msg-1", ToolCallID: "call-1"}, true).Admit(ctx, write); err == nil {
		t.Fatal("unreviewed change")
	}
	requests, err := frame.PendingWrites(ctx, entry, 3, nil)
	if err != nil || len(requests) != 1 {
		t.Fatal("challenge", err)
	}
	c := requests[0]
	plan, err := databaseReviewer{decides: true}.writePlan(ctx, c, workspace.ReviewAwaitingApproval)
	testutil.FailErr(t, "plan", err)
	if plan.Reason != "" || plan.Generation != 3 || plan.ParameterCount != 1 || plan.SessionID != "chat" || plan.MessageID != "msg-1" || plan.ToolCallID != "call-1" || plan.Statement != "" || len(plan.Impacts) != 1 || plan.Impacts[0].ExistingRows != 6 || plan.Impacts[0].Effect != string(schema.EffectUpdateFiltered) || plan.Impacts[0].Table != "work" {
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
