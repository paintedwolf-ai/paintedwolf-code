package api

import (
	"encoding/json"
	"net/http"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestWatchReadbackRequiresCompleteReceiptsAcrossScopes(t *testing.T) {
	env := newWatchAPITestEnv(t)
	ctx := people.WithCaller(t.Context(), env.owner)
	proj := createProjectForTest(t, env.srv, resolveTestPath(t, t.TempDir()))
	session, err := env.store.Sessions.Create(ctx, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, proj.ID)
	testutil.FailErr(t, "create session", err)
	reg, err := env.watches.Register(ctx, watch.RegisterRequest{
		Owner:      watch.Owner{Kind: watch.OwnerSession, ProjectID: proj.ID, SessionID: session.ID},
		Conditions: []awaitstore.Condition{{Kind: "timer", DelayMS: 120_000}},
	})
	testutil.FailErr(t, "register timer", err)
	projectPath := "/v1/projects/" + proj.ID + "/watches"
	sessionPath := "/v1/sessions/" + session.ID + "/watches"
	detail := sessionPath + "/" + reg.Handle
	if rec := env.doJSON(t, http.MethodPost, detail+"/cancel", nil); rec.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
	}
	paths := []string{projectPath, projectPath + "/" + reg.WatchID, sessionPath, detail}
	for _, path := range paths {
		if rec := env.doJSON(t, http.MethodGet, path, nil); rec.Code != http.StatusOK {
			t.Fatalf("read %s: %d %s", path, rec.Code, rec.Body)
		}
	}
	_, err = env.watches.Database().ExecContext(ctx, "UPDATE watch_registrations SET final_receipt_json='[]' WHERE watch_id=?", reg.WatchID)
	testutil.FailErr(t, "corrupt the terminal receipt", err)
	for _, path := range paths {
		assertErrorResponse(t, env.doJSON(t, http.MethodGet, path, nil), http.StatusInternalServerError, "internal_error")
	}
	if rec := env.doJSON(t, http.MethodGet, projectPath+"?owner=person", nil); rec.Code != http.StatusOK {
		t.Fatalf("unrelated person watch read failed: %d %s", rec.Code, rec.Body)
	}
}

func TestWatchInvalidRequestsPreserveRevisionAndProposal(t *testing.T) {
	env := newWatchAPITestEnv(t)
	ctx := people.WithCaller(t.Context(), env.owner)
	proj := createProjectForTest(t, env.srv, resolveTestPath(t, t.TempDir()))
	session, err := env.store.Sessions.Create(ctx, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, proj.ID)
	testutil.FailErr(t, "create session", err)
	reg, err := env.watches.Register(ctx, watch.RegisterRequest{
		Owner:      watch.Owner{Kind: watch.OwnerSession, ProjectID: proj.ID, SessionID: session.ID},
		Conditions: []awaitstore.Condition{{Kind: "timer", DelayMS: 900_000}}, Repeat: true, Delivery: watch.DeliveryCollect,
	})
	testutil.FailErr(t, "register recurring watch", err)
	projectPath := "/v1/projects/" + proj.ID + "/watches"
	keepPath := "/v1/sessions/" + session.ID + "/watches/" + reg.Handle + "/keep"
	before, err := env.watches.ProjectWatchSequence(ctx, proj.ID)
	testutil.FailErr(t, "initial project sequence", err)
	for _, conditions := range [][]wire.WatchCondition{{}, {{Kind: "timer", EveryMinutes: new(int64(0))}}, {{Kind: "timer", DelayMs: new(int64(-1))}}} {
		body := map[string]any{"name": "review", "prompt": "Review", "conditions": conditions}
		for _, path := range []string{projectPath, keepPath} {
			assertErrorResponse(t, env.doJSON(t, http.MethodPost, path, body), http.StatusUnprocessableEntity, "watch_condition_invalid")
		}
	}
	after, err := env.watches.ProjectWatchSequence(ctx, proj.ID)
	testutil.FailErr(t, "project sequence after rejection", err)
	if after != before {
		t.Fatalf("rejection advanced project sequence %d -> %d", before, after)
	}

	rec := env.doJSON(t, http.MethodPost, keepPath, wire.KeepWatchRequest{Name: "review", Prompt: "Review"})
	if rec.Code != http.StatusOK {
		t.Fatalf("proposal no longer usable: %d %s", rec.Code, rec.Body)
	}
	var kept wire.KeepWatchResponse
	testutil.FailErr(t, "decode keep", json.Unmarshal(rec.Body.Bytes(), &kept))
	sw := kept.StandingWatch
	detail := projectPath + "/" + sw.WatchID
	rec = env.doJSON(t, http.MethodPatch, detail, wire.UpdateStandingWatchRequest{Revision: sw.Revision, State: new(wire.StandingWatchUpdateState("paused"))})
	assertErrorResponse(t, rec, http.StatusBadRequest, "invalid_request")
	rec = env.doJSON(t, http.MethodPost, detail+"/run", map[string]any{"revision": "invalid"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid run: %d %s", rec.Code, rec.Body)
	}
	rec = env.doJSON(t, http.MethodGet, detail, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get standing watch: %d %s", rec.Code, rec.Body)
	}
	var current wire.ProjectWatch
	testutil.FailErr(t, "decode watch", json.Unmarshal(rec.Body.Bytes(), &current))
	if current.StandingWatch == nil || current.Revision != sw.Revision || current.StandingWatch.State != sw.State || current.WatchID != sw.WatchID {
		t.Fatalf("invalid mutation changed watch: %+v", current)
	}
	runs, err := watch.ListWatchRunsWindow(ctx, env.watches, proj.ID, env.clock.Now())
	testutil.FailErr(t, "read runs", err)
	if len(runs) != 0 {
		t.Fatalf("invalid request admitted a run: %+v", runs)
	}
}
