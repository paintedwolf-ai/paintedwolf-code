package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/people/personactions"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testtool"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/watch"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type fixedTestClock struct{ now time.Time }

func (c *fixedTestClock) Now() time.Time { return c.now }

func (c *fixedTestClock) Mono() time.Duration { return time.Duration(c.now.UnixNano()) }

type watchAPITestEnv struct {
	srv         *Server
	watches     *watch.Store
	clock       *fixedTestClock
	hub         *events.MemoryHub
	outbox      *eventoutbox.Outbox
	store       *store.Repositories
	projects    project.Registry
	sessions    *session.Host
	owner       people.Person
	unpricedMdl string
}

func newWatchAPITestEnv(t *testing.T) *watchAPITestEnv {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "store.db")
	st := store.NewSQL(sqlDB)
	projReg := project.NewSQLRegistry(sqlDB)
	hub := events.NewMemoryHub()
	publisher := &events.Publisher{Hub: hub}
	outbox := eventoutbox.New(sqlDB, hub)
	ctx, cancelOutbox := context.WithCancel(t.Context())
	outbox.Start(ctx)
	t.Cleanup(func() {
		cancelOutbox()
		_ = outbox.Close()
	})

	clock := &fixedTestClock{now: time.Date(2026, 11, 24, 16, 0, 0, 0, time.UTC)}
	watchStore := watch.NewStore(sqlDB, clock, watch.ProjectRootAuthority(sqlDB))
	watchStore.SetEventOutbox(outbox)

	unpricedModel := "mock:unpriced-special"
	watchStore.Standing().SetCallbacks(watch.StandingCallbacks{
		ModelPriceCheck: func(_ context.Context, _, modelID string) (bool, error) {
			return strings.TrimSpace(modelID) != unpricedModel, nil
		},
		ProjectDefaults: func(_ context.Context, _ []string) (string, string, string) {
			return "plan", "mock:gpt-test", "America/New_York"
		},
		SessionTargetCheck: func(c context.Context, projID, sessID string) (bool, bool, error) {
			sess, err := st.Sessions.Get(c, sessID)
			if err != nil || sess == nil || sess.ProjectID != projID {
				return false, false, nil
			}
			return true, false, nil
		},
		RunDispatcher: func(c context.Context, sw watch.StandingWatch, run watch.WatchRun, _ string) (watch.StandingRunDispatchOutcome, error) {
			callerCtx := people.WithCaller(c, people.Person{ID: sw.OwnerPersonID, Role: wire.PersonRoleOwner})
			sess, err := st.Sessions.Create(callerCtx, wire.CreateSessionRequest{
				ProjectID: sw.ProjectID,
				Posture:   wire.SessionPostureBuild,
			}, sw.ProjectID)
			if err != nil {
				return watch.StandingRunDispatchOutcome{}, err
			}
			tx, err := watchStore.Database().BeginTx(c, nil)
			if err != nil {
				return watch.StandingRunDispatchOutcome{}, err
			}
			defer func() { _ = tx.Rollback() }()
			if sw.Target.Kind == "new_chat" && run.SessionID == "" {
				if err := watchStore.Standing().LinkRunSessionTx(c, tx, run.RunID, sess.ID); err != nil {
					return watch.StandingRunDispatchOutcome{}, err
				}
			}
			if err := watchStore.Standing().AdmitRunTx(c, tx, run.RunID, sess.ID); err != nil {
				return watch.StandingRunDispatchOutcome{}, err
			}
			if err := tx.Commit(); err != nil {
				return watch.StandingRunDispatchOutcome{}, err
			}
			return watch.StandingRunDispatchOutcome{SessionID: sess.ID}, nil
		},
	})
	watchStore.SetEventOutbox(outbox)

	reg := toolstest.NewRegistry()
	mock := llm.NewMockProvider(testMockConfig(t))
	mgr := session.NewHost(st, session.Models{
		Client: mock,
		Limits: settings.DefaultSessionLimits(),
	}, reg)
	mgr.SetDataDir(t.TempDir())
	mgr.SetProjectRegistry(projReg)
	mgr.Coordinator.Guards.SetToolMetadata(testtool.RegistryInvoker{Registry: reg})
	wireTestBindingRegistry(t)
	testutil.FailErr(t, "install anchor registry", mgr.Coordinator.Guidance.InstallAnchorRegistry())

	srv := newServerForTest(t, Dependencies{
		Core: CoreDependencies{
			Database:      sqlDB,
			Store:         st,
			Projects:      projReg,
			Sessions:      mgr,
			Watches:       watchStore,
			PersonActions: personactions.New(sqlDB),
		},
		Host: HostDependencies{
			Events:         hub,
			EventPublisher: publisher,
		},
	})
	owner, err := srv.peopleStore.HostOwner(t.Context())
	testutil.FailErr(t, "host owner", err)

	return &watchAPITestEnv{
		srv:         srv,
		watches:     watchStore,
		clock:       clock,
		hub:         hub,
		outbox:      outbox,
		store:       st,
		projects:    projReg,
		sessions:    mgr,
		owner:       owner,
		unpricedMdl: unpricedModel,
	}
}

func (env *watchAPITestEnv) doJSON(t *testing.T, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		testutil.FailErr(t, "marshal request", err)
		buf = bytes.NewReader(raw)
	} else {
		buf = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, buf)
	req.Header.Set("Authorization", "Bearer "+TestAPIToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	return rec
}

func TestStandingWatchCRUDAndProjectListing(t *testing.T) {
	env := newWatchAPITestEnv(t)
	ctx := people.WithCaller(t.Context(), env.owner)
	proj := createProjectForTest(t, env.srv, resolveTestPath(t, t.TempDir()))
	sess, err := env.store.Sessions.Create(ctx, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, proj.ID)
	testutil.FailErr(t, "create session", err)

	rec := env.doJSON(t, http.MethodPost, "/v1/projects/"+proj.ID+"/watches", wire.CreateStandingWatchRequest{
		Name:    "Unpriced check",
		Prompt:  "Review main",
		ModelID: new(env.unpricedMdl),
		Conditions: []wire.WatchCondition{{
			Kind:         "timer",
			EveryMinutes: new(int64(60)),
		}},
	})
	assertErrorResponse(t, rec, http.StatusUnprocessableEntity, "watch_spend_unenforceable")

	rec = env.doJSON(t, http.MethodPost, "/v1/projects/"+proj.ID+"/watches", wire.CreateStandingWatchRequest{
		Name:   "Invalid process watch",
		Prompt: "Check process",
		Conditions: []wire.WatchCondition{{
			Kind:      "process_done",
			ProcessID: "proc-1",
		}},
	})
	assertErrorResponse(t, rec, http.StatusUnprocessableEntity, "watch_condition_invalid")

	rec = env.doJSON(t, http.MethodPost, "/v1/projects/"+proj.ID+"/watches", wire.CreateStandingWatchRequest{
		Name:                 "Weekday commit review",
		Prompt:               "Summarize new commits on main.",
		RunSpendLimitNanoUsd: new(int64(2_000_000_000)),
		DailyRunCap:          new(5),
		TimeZone:             "America/New_York",
		Conditions: []wire.WatchCondition{{
			Kind: "timer",
			Calendar: &wire.WatchCalendarSchedule{
				Days:  []string{"weekdays"},
				Times: []string{"09:00"},
			},
		}},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create standing watch status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created wire.StandingWatch
	testutil.FailErr(t, "decode created watch", json.Unmarshal(rec.Body.Bytes(), &created))
	if created.Revision != 1 || created.State != "enabled" || created.ConditionSummary != "Weekdays at 09:00 (America/New_York)" {
		t.Fatalf("unexpected created watch: %+v", created)
	}

	rec = env.doJSON(t, http.MethodPost, "/v1/projects/"+proj.ID+"/watches", wire.CreateStandingWatchRequest{
		Name:   "weekday commit review",
		Prompt: "Duplicate",
		Conditions: []wire.WatchCondition{{
			Kind:         "timer",
			EveryMinutes: new(int64(30)),
		}},
	})
	assertErrorResponse(t, rec, http.StatusConflict, "watch_name_taken")

	agentRec, err := env.watches.Register(ctx, watch.RegisterRequest{
		Owner:      watch.Owner{Kind: watch.OwnerSession, ProjectID: proj.ID, SessionID: sess.ID},
		Conditions: []awaitstore.Condition{{Kind: "timer", DelayMS: 120_000}},
	})
	testutil.FailErr(t, "register agent watch", err)

	rec = env.doJSON(t, http.MethodGet, "/v1/projects/"+proj.ID+"/watches", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list project watches status=%d body=%s", rec.Code, rec.Body.String())
	}
	var projList wire.ProjectWatchSnapshot
	testutil.FailErr(t, "decode project watch list", json.Unmarshal(rec.Body.Bytes(), &projList))
	if len(projList.Watches) != 2 || projList.DailySpendCapNanoUsd != 10_000_000_000 || projList.EnabledStandingTotal != 1 {
		t.Fatalf("unexpected project watch list: %+v", projList)
	}

	rec = env.doJSON(t, http.MethodPost, "/v1/projects/"+proj.ID+"/watches/"+agentRec.WatchID+"/pause", wire.StandingWatchRevisionRequest{Revision: 1})
	assertErrorResponse(t, rec, http.StatusConflict, "watch_not_person_owned")

	rec = env.doJSON(t, http.MethodGet, "/v1/projects/"+proj.ID+"/watches/"+agentRec.WatchID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("getProjectWatch agent status=%d body=%s", rec.Code, rec.Body.String())
	}
	var gotAgentPW wire.ProjectWatch
	testutil.FailErr(t, "decode project agent watch", json.Unmarshal(rec.Body.Bytes(), &gotAgentPW))
	if gotAgentPW.SessionID != sess.ID || gotAgentPW.Handle != agentRec.Handle || gotAgentPW.AgentWatch == nil {
		t.Fatalf("unexpected project agent watch: %+v", gotAgentPW)
	}
}

func TestStandingWatchLifecycleRunsAndProvenance(t *testing.T) {
	env := newWatchAPITestEnv(t)
	ctx := people.WithCaller(t.Context(), env.owner)
	proj := createProjectForTest(t, env.srv, resolveTestPath(t, t.TempDir()))

	rec := env.doJSON(t, http.MethodPost, "/v1/projects/"+proj.ID+"/watches", wire.CreateStandingWatchRequest{
		Name:                 "Weekday commit review",
		Prompt:               "Summarize new commits on main.",
		RunSpendLimitNanoUsd: new(int64(2_000_000_000)),
		DailyRunCap:          new(5),
		TimeZone:             "America/New_York",
		Conditions: []wire.WatchCondition{{
			Kind: "timer",
			Calendar: &wire.WatchCalendarSchedule{
				Days:  []string{"weekdays"},
				Times: []string{"09:00"},
			},
		}},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create standing watch status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created wire.StandingWatch
	testutil.FailErr(t, "decode created watch", json.Unmarshal(rec.Body.Bytes(), &created))

	newCap := 2
	rec = env.doJSON(t, http.MethodPatch, "/v1/projects/"+proj.ID+"/watches/"+created.WatchID, wire.UpdateStandingWatchRequest{
		Revision:    99,
		DailyRunCap: &newCap,
	})
	assertErrorResponse(t, rec, http.StatusConflict, "watch_revision_conflict")

	rec = env.doJSON(t, http.MethodPatch, "/v1/projects/"+proj.ID+"/watches/"+created.WatchID, wire.UpdateStandingWatchRequest{
		Revision:    created.Revision,
		DailyRunCap: &newCap,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("update standing watch status=%d body=%s", rec.Code, rec.Body.String())
	}
	var updated wire.StandingWatch
	testutil.FailErr(t, "decode updated watch", json.Unmarshal(rec.Body.Bytes(), &updated))
	if updated.DailyRunCap != 2 || updated.Revision != 2 {
		t.Fatalf("unexpected updated watch: %+v", updated)
	}

	rec = env.doJSON(t, http.MethodPost, "/v1/projects/"+proj.ID+"/watches/"+created.WatchID+"/pause", wire.StandingWatchRevisionRequest{Revision: updated.Revision})
	if rec.Code != http.StatusOK {
		t.Fatalf("pause status=%d body=%s", rec.Code, rec.Body.String())
	}
	var paused wire.StandingWatch
	testutil.FailErr(t, "decode paused watch", json.Unmarshal(rec.Body.Bytes(), &paused))
	if paused.State != "paused" {
		t.Fatalf("expected paused state, got %+v", paused)
	}

	rec = env.doJSON(t, http.MethodPost, "/v1/projects/"+proj.ID+"/watches/"+created.WatchID+"/resume", wire.StandingWatchRevisionRequest{Revision: paused.Revision})
	if rec.Code != http.StatusOK {
		t.Fatalf("resume status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resumed wire.StandingWatch
	testutil.FailErr(t, "decode resumed watch", json.Unmarshal(rec.Body.Bytes(), &resumed))
	if resumed.State != "enabled" {
		t.Fatalf("expected enabled state, got %+v", resumed)
	}

	rec = env.doJSON(t, http.MethodPost, "/v1/projects/"+proj.ID+"/watches/"+created.WatchID+"/run", wire.StandingWatchRevisionRequest{Revision: resumed.Revision})
	if rec.Code != http.StatusOK {
		t.Fatalf("run now status=%d body=%s", rec.Code, rec.Body.String())
	}
	var run1 wire.WatchRun
	testutil.FailErr(t, "decode run1", json.Unmarshal(rec.Body.Bytes(), &run1))
	if run1.Status != "running" || run1.SessionID == "" {
		t.Fatalf("unexpected run1: %+v", run1)
	}

	rec = env.doJSON(t, http.MethodPost, "/v1/projects/"+proj.ID+"/watches/"+created.WatchID+"/run", wire.StandingWatchRevisionRequest{Revision: resumed.Revision})
	assertErrorResponse(t, rec, http.StatusConflict, "watch_run_active")

	testutil.FailErr(t, "settle run1", env.watches.Standing().SettleRun(ctx, run1.SessionID, watch.RunCompleted))
	rec = env.doJSON(t, http.MethodPost, "/v1/projects/"+proj.ID+"/watches/"+created.WatchID+"/run", wire.StandingWatchRevisionRequest{Revision: resumed.Revision})
	if rec.Code != http.StatusOK {
		t.Fatalf("second run now status=%d body=%s", rec.Code, rec.Body.String())
	}
	var run2 wire.WatchRun
	testutil.FailErr(t, "decode run2", json.Unmarshal(rec.Body.Bytes(), &run2))
	testutil.FailErr(t, "settle run2", env.watches.Standing().SettleRun(ctx, run2.SessionID, watch.RunCompleted))

	rec = env.doJSON(t, http.MethodPost, "/v1/projects/"+proj.ID+"/watches/"+created.WatchID+"/run", wire.StandingWatchRevisionRequest{Revision: resumed.Revision})
	assertErrorResponse(t, rec, http.StatusConflict, "watch_daily_cap_reached")

	rec = env.doJSON(t, http.MethodGet, "/v1/projects/"+proj.ID+"/watches/"+created.WatchID+"/runs?limit=1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("listWatchRuns page 1 status=%d body=%s", rec.Code, rec.Body.String())
	}
	var page1 wire.WatchRunListResponse
	testutil.FailErr(t, "decode page1", json.Unmarshal(rec.Body.Bytes(), &page1))
	if len(page1.Runs) != 1 || page1.NextCursor == "" {
		t.Fatalf("expected 1 run and next_cursor, got %+v", page1)
	}
	rec = env.doJSON(t, http.MethodGet, "/v1/projects/"+proj.ID+"/watches/"+created.WatchID+"/runs?limit=1&cursor="+page1.NextCursor, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("listWatchRuns page 2 status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.doJSON(t, http.MethodGet, "/v1/projects/"+proj.ID+"/watches/"+created.WatchID+"/runs?limit=1&cursor="+created.WatchID, nil)
	assertErrorResponse(t, rec, http.StatusBadRequest, "invalid_page_cursor")
	rec = env.doJSON(t, http.MethodGet, "/v1/projects/"+proj.ID+"/watches/"+created.WatchID+"/runs?limit=1&cursor=bad-cursor", nil)
	assertErrorResponse(t, rec, http.StatusBadRequest, "invalid_page_cursor")

	rec = env.doJSON(t, http.MethodGet, "/v1/sessions/"+run1.SessionID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get run session status=%d body=%s", rec.Code, rec.Body.String())
	}
	var runSess wire.Session
	testutil.FailErr(t, "decode run session", json.Unmarshal(rec.Body.Bytes(), &runSess))
	if runSess.UI == nil || runSess.UI.StandingWatch == nil || runSess.UI.StandingWatch.Deleted {
		t.Fatalf("expected live standing watch provenance on session, got %+v", runSess.UI)
	}

	rec = env.doJSON(t, http.MethodDelete, "/v1/projects/"+proj.ID+"/watches/"+created.WatchID+"?revision="+strconv.Itoa(resumed.Revision), nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete standing watch status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = env.doJSON(t, http.MethodGet, "/v1/sessions/"+run1.SessionID, nil)
	var deletedRunSess wire.Session
	testutil.FailErr(t, "decode run session after delete", json.Unmarshal(rec.Body.Bytes(), &deletedRunSess))
	if deletedRunSess.UI == nil || deletedRunSess.UI.StandingWatch == nil || !deletedRunSess.UI.StandingWatch.Deleted || deletedRunSess.UI.StandingWatch.WatchName != "Weekday commit review" {
		t.Fatalf("expected deleted standing watch provenance on surviving chat, got %+v", deletedRunSess.UI)
	}
	for _, owner := range []string{"all", "person", "agent"} {
		rec = env.doJSON(t, http.MethodGet, "/v1/projects/"+proj.ID+"/watches?owner="+owner, nil)
		var result wire.ProjectWatchSnapshot
		testutil.FailErr(t, "project outcomes after delete", json.Unmarshal(rec.Body.Bytes(), &result))
		want := 2
		if owner == "agent" {
			want = 0
		}
		if result.Runs == nil || len(result.Runs) != want || result.Sequence <= run2.Sequence || len(result.Watches) != 0 {
			t.Fatalf("owner %s readback=%+v", owner, result)
		}
		for _, saved := range result.Runs {
			if saved.WatchState != "deleted" || saved.WatchName != updated.Name || saved.Status != "completed" || saved.SessionID == "" {
				t.Fatal(saved)
			}
		}
	}
}

func TestWatchAuthorizationAndDisabledTakeover(t *testing.T) {
	env := newWatchAPITestEnv(t)
	ctx := people.WithCaller(t.Context(), env.owner)
	proj := createProjectForTest(t, env.srv, resolveTestPath(t, t.TempDir()))
	sess, err := env.store.Sessions.Create(ctx, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, proj.ID)
	testutil.FailErr(t, "create session", err)

	// Missing/invalid bearer token returns 401 unauthorized.
	unauthReq := httptest.NewRequest(http.MethodGet, "/v1/projects/"+proj.ID+"/watches", nil)
	unauthRec := httptest.NewRecorder()
	env.srv.ServeHTTP(unauthRec, unauthReq)
	assertErrorResponse(t, unauthRec, http.StatusUnauthorized, "unauthorized")

	// Guest role fails authorizeOperation with 403 forbidden.
	guestCtx := people.WithCaller(t.Context(), people.Person{ID: uuid.NewString(), Role: wire.PersonRole("guest")})
	forbRec := httptest.NewRecorder()
	env.srv.authorizeOperation(operationGetProjectWatchSnapshot, env.srv.Routes.Watches.handleGetProjectWatchSnapshot)(
		forbRec, httptest.NewRequestWithContext(guestCtx, http.MethodGet, "/v1/projects/"+proj.ID+"/watches", nil))
	assertErrorResponse(t, forbRec, http.StatusForbidden, "forbidden")

	forbKeep := httptest.NewRecorder()
	env.srv.authorizeOperation(operationKeepWatch, env.srv.Routes.Watches.handleKeepWatch)(
		forbKeep, httptest.NewRequestWithContext(guestCtx, http.MethodPost, "/v1/sessions/"+sess.ID+"/watches/watch-1/keep", strings.NewReader("{}")))
	assertErrorResponse(t, forbKeep, http.StatusForbidden, "forbidden")

	// Current ownership is required even when an outer route accepted the caller.
	sw, err := env.watches.Standing().Create(ctx, env.owner.ID, watch.StandingWatchInput{
		ProjectID:  proj.ID,
		Name:       "Owner-guarded watch",
		Prompt:     "Check status",
		Conditions: []awaitstore.Condition{{Kind: "timer", EveryMinutes: 30}},
	})
	testutil.FailErr(t, "create standing watch", err)

	otherMember := people.Person{ID: uuid.NewString(), Role: wire.PersonRoleOwner}
	otherCtx := people.WithCaller(t.Context(), otherMember)

	invoke := func(c context.Context, method, path string, body any) *httptest.ResponseRecorder {
		rctx := chiRouteRequest(c, method, path, body, map[string]string{"id": proj.ID, "watch_id": sw.WatchID})
		rec := httptest.NewRecorder()
		switch {
		case method == http.MethodDelete:
			env.srv.Routes.Watches.handleDeleteStandingWatch(rec, rctx)
		case method == http.MethodPatch:
			env.srv.Routes.Watches.handleUpdateStandingWatch(rec, rctx)
		case strings.HasSuffix(path, "/pause"):
			env.srv.Routes.Watches.handlePauseStandingWatch(rec, rctx)
		case strings.HasSuffix(path, "/resume"):
			env.srv.Routes.Watches.handleResumeStandingWatch(rec, rctx)
		case strings.HasSuffix(path, "/run"):
			env.srv.Routes.Watches.handleRunStandingWatchNow(rec, rctx)
		}
		return rec
	}

	path := "/v1/projects/" + proj.ID + "/watches/" + sw.WatchID
	for _, query := range []string{"", "?revision=0", "?revision=-1", "?revision=1&revision=2"} {
		assertErrorResponse(t, invoke(ctx, http.MethodDelete, path+query, nil), http.StatusBadRequest, "invalid_query")
	}
	assertErrorResponse(t, invoke(otherCtx, http.MethodDelete, path+"?revision=1", nil), http.StatusForbidden, "watch_not_owner")
	assertErrorResponse(t, invoke(ctx, http.MethodDelete, path+"?revision=2", nil), http.StatusConflict, "watch_revision_conflict")
	assertErrorResponse(t, invoke(ctx, http.MethodPost, path+"/run", map[string]int{}), http.StatusBadRequest, "invalid_request")
	assertErrorResponse(t, invoke(ctx, http.MethodPost, path+"/run", wire.StandingWatchRevisionRequest{Revision: 2}), http.StatusConflict, "watch_revision_conflict")
	unchanged, err := env.watches.Standing().Get(ctx, proj.ID, sw.WatchID)
	testutil.FailErr(t, "read rejected mutations", err)
	if unchanged.Revision != sw.Revision || unchanged.State != sw.State {
		t.Fatalf("rejected action changed watch: %+v", unchanged)
	}

	newPrompt := "Tampered prompt"
	assertErrorResponse(t, invoke(otherCtx, http.MethodPatch, "/v1/projects/"+proj.ID+"/watches/"+sw.WatchID, wire.UpdateStandingWatchRequest{
		Revision: sw.Revision, Prompt: &newPrompt,
	}), http.StatusForbidden, "watch_not_owner")

	assertErrorResponse(t, invoke(otherCtx, http.MethodPost, "/v1/projects/"+proj.ID+"/watches/"+sw.WatchID+"/run", wire.StandingWatchRevisionRequest{Revision: sw.Revision}),
		http.StatusForbidden, "watch_not_owner")

	assertErrorResponse(t, invoke(otherCtx, http.MethodPost, "/v1/projects/"+proj.ID+"/watches/"+sw.WatchID+"/pause", wire.StandingWatchRevisionRequest{Revision: sw.Revision}), http.StatusForbidden, "watch_not_owner")
	pauseRec := invoke(ctx, http.MethodPost, "/v1/projects/"+proj.ID+"/watches/"+sw.WatchID+"/pause", wire.StandingWatchRevisionRequest{Revision: sw.Revision})
	if pauseRec.Code != http.StatusOK {
		t.Fatalf("owner pause status=%d body=%s", pauseRec.Code, pauseRec.Body.String())
	}
	var paused wire.StandingWatch
	testutil.FailErr(t, "decode owner pause", json.Unmarshal(pauseRec.Body.Bytes(), &paused))

	// Non-owner cannot resume.
	assertErrorResponse(t, invoke(otherCtx, http.MethodPost, "/v1/projects/"+proj.ID+"/watches/"+sw.WatchID+"/resume", wire.StandingWatchRevisionRequest{Revision: paused.Revision}),
		http.StatusForbidden, "watch_not_owner")

	// Mark watch disabled under a revoked former owner, then verify an active member can enable and become owner.
	formerOwner := uuid.NewString()
	_, _ = env.watches.Database().ExecContext(ctx, `PRAGMA foreign_keys = OFF`)
	_, err = env.watches.Database().ExecContext(ctx,
		`UPDATE watch_registrations SET owner_person_id = ?, state = 'disabled', state_reason = 'owner_access_revoked', revision = revision + 1 WHERE watch_id = ?`,
		formerOwner, sw.WatchID)
	_, _ = env.watches.Database().ExecContext(ctx, `PRAGMA foreign_keys = ON`)
	testutil.FailErr(t, "mark disabled", err)

	enableState := wire.StandingWatchUpdateStateEnabled
	takeoverRec := invoke(ctx, http.MethodPatch, "/v1/projects/"+proj.ID+"/watches/"+sw.WatchID, wire.UpdateStandingWatchRequest{
		Revision: paused.Revision + 1,
		State:    &enableState,
	})
	if takeoverRec.Code != http.StatusOK {
		t.Fatalf("disabled takeover status=%d body=%s", takeoverRec.Code, takeoverRec.Body.String())
	}
	var takenOver wire.StandingWatch
	testutil.FailErr(t, "decode takeover", json.Unmarshal(takeoverRec.Body.Bytes(), &takenOver))
	if takenOver.OwnerPersonID != env.owner.ID || takenOver.State != "enabled" {
		t.Fatalf("expected %s to become owner of enabled watch, got %+v", env.owner.ID, takenOver)
	}
}

func openProjectWatchSSE(t *testing.T, baseURL, projectID, after string) (*http.Response, *bufio.Reader, context.CancelFunc) {
	t.Helper()
	sctx, cancel := context.WithCancel(t.Context())
	url := baseURL + "/v1/events?project_id=" + projectID
	if after != "" {
		url += "&after=" + after
	}
	req, reqErr := http.NewRequestWithContext(sctx, http.MethodGet, url, nil)
	testutil.FailErr(t, "build SSE req", reqErr)
	req.Header.Set("Authorization", "Bearer "+TestAPIToken)
	resp, doErr := http.DefaultClient.Do(req)
	testutil.FailErr(t, "open SSE", doErr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status=%d", resp.StatusCode)
	}
	return resp, bufio.NewReader(resp.Body), cancel
}

func readNextWatchUpdatedEnvelope(t *testing.T, reader *bufio.Reader) (string, wire.WatchEvent) {
	t.Helper()
	for {
		line, readErr := reader.ReadString('\n')
		testutil.FailErr(t, "read SSE line", readErr)
		line = strings.TrimRight(line, "\r\n")
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		var envEvent struct {
			Cursor string          `json:"cursor"`
			Topic  wire.EventTopic `json:"topic"`
			Data   json.RawMessage `json:"data"`
		}
		testutil.FailErr(t, "decode SSE envelope", json.Unmarshal([]byte(strings.TrimSpace(data)), &envEvent))
		if envEvent.Topic == wire.EventTopicWatchUpdated {
			var ev wire.WatchEvent
			testutil.FailErr(t, "decode WatchEvent", json.Unmarshal(envEvent.Data, &ev))
			return envEvent.Cursor, ev
		}
	}
}

func TestSessionWatchKeepCancelAndSSEReconnectReceipts(t *testing.T) {
	env := newWatchAPITestEnv(t)
	ctx := people.WithCaller(t.Context(), env.owner)
	baseURL := startTestHTTPServer(t, env.srv)
	proj := createProjectForTest(t, env.srv, resolveTestPath(t, t.TempDir()))
	sess, err := env.store.Sessions.Create(ctx, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, proj.ID)
	testutil.FailErr(t, "create session", err)

	resp1, reader1, cancel1 := openProjectWatchSSE(t, baseURL, proj.ID, "")
	defer func() {
		cancel1()
		_ = resp1.Body.Close()
	}()

	plainRec, err := env.watches.Register(ctx, watch.RegisterRequest{
		Owner:      watch.Owner{Kind: watch.OwnerSession, ProjectID: proj.ID, SessionID: sess.ID},
		Conditions: []awaitstore.Condition{{Kind: "timer", DelayMS: 900_000}},
		Repeat:     true,
		Delivery:   watch.DeliveryCollect,
	})
	testutil.FailErr(t, "register plain watch", err)

	draftRec, err := env.watches.Register(ctx, watch.RegisterRequest{
		Owner:      watch.Owner{Kind: watch.OwnerSession, ProjectID: proj.ID, SessionID: sess.ID},
		Conditions: []awaitstore.Condition{{Kind: "timer", Calendar: &awaitstore.CalendarSpec{Days: []string{"weekdays"}, Times: []string{"09:00"}}}},
		Standing:   &watch.StandingDraft{Name: "Morning check", Prompt: "Check build health."},
	})
	testutil.FailErr(t, "register draft watch", err)

	procRec, err := env.watches.Register(ctx, watch.RegisterRequest{
		Owner:      watch.Owner{Kind: watch.OwnerSession, ProjectID: proj.ID, SessionID: sess.ID},
		Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"proc-live"}}},
	})
	testutil.FailErr(t, "register process watch", err)

	for range 3 {
		_, _ = readNextWatchUpdatedEnvelope(t, reader1)
	}

	gitRec, err := env.watches.Register(ctx, watch.RegisterRequest{
		Owner:      watch.Owner{Kind: watch.OwnerSession, ProjectID: proj.ID, SessionID: sess.ID},
		Conditions: []awaitstore.Condition{{Kind: "http_ready", URL: "http://127.0.0.1:9999/health"}},
	})
	testutil.FailErr(t, "register http watch", err)
	_, _ = readNextWatchUpdatedEnvelope(t, reader1)

	patchDeliv := env.doJSON(t, http.MethodPatch, "/v1/sessions/"+sess.ID+"/watches/"+gitRec.Handle, wire.UpdateWatchDeliveryRequest{
		Delivery: "wake",
	})
	if patchDeliv.Code != http.StatusOK {
		t.Fatalf("updateWatchDelivery status=%d body=%s", patchDeliv.Code, patchDeliv.Body.String())
	}
	var toggled wire.AgentWatch
	testutil.FailErr(t, "decode toggled watch", json.Unmarshal(patchDeliv.Body.Bytes(), &toggled))
	if toggled.Delivery != "wake" || toggled.Revision != 2 {
		t.Fatalf("unexpected toggled watch: %+v", toggled)
	}
	lastCursor, _ := readNextWatchUpdatedEnvelope(t, reader1)

	badKeep := env.doJSON(t, http.MethodPost, "/v1/sessions/"+sess.ID+"/watches/"+procRec.Handle+"/keep", wire.KeepWatchRequest{
		Name:   "Bad keep",
		Prompt: "Cannot keep process",
	})
	assertErrorResponse(t, badKeep, http.StatusConflict, "watch_keep_unavailable")

	cancel1()
	_ = resp1.Body.Close()

	cancelDraft := env.doJSON(t, http.MethodPost, "/v1/sessions/"+sess.ID+"/watches/"+draftRec.Handle+"/cancel", nil)
	if cancelDraft.Code != http.StatusOK {
		t.Fatalf("cancelWatch draft status=%d body=%s", cancelDraft.Code, cancelDraft.Body.String())
	}
	var cancelResp wire.CancelWatchResponse
	testutil.FailErr(t, "decode cancel response", json.Unmarshal(cancelDraft.Body.Bytes(), &cancelResp))
	if cancelResp.Receipt.TerminalOutcome != "dismissed" || cancelResp.Watch.State != "terminal" {
		t.Fatalf("expected dismissed outcome, got %+v", cancelResp)
	}

	keepURL := "/v1/sessions/" + sess.ID + "/watches/" + plainRec.Handle + "/keep"
	for _, field := range []string{"daily_run_cap", "min_gap_minutes", "run_spend_limit_nano_usd"} {
		refused := env.doJSON(t, http.MethodPost, keepURL, map[string]any{"name": "Keep", "prompt": "Review", field: 0})
		if refused.Code < 400 || refused.Code >= 500 {
			t.Fatalf("zero %s: %d %s", field, refused.Code, refused.Body.String())
		}
	}
	request := wire.KeepWatchRequest{
		Name:   "Every 15m status",
		Prompt: "Check CI every 15m.", AllowUnpriced: new(false),
	}
	keepPlain := env.doJSON(t, http.MethodPost, keepURL, request)
	if keepPlain.Code != http.StatusOK {
		t.Fatalf("keepWatch status=%d body=%s", keepPlain.Code, keepPlain.Body.String())
	}
	var keepResp wire.KeepWatchResponse
	testutil.FailErr(t, "decode keep response", json.Unmarshal(keepPlain.Body.Bytes(), &keepResp))
	if keepResp.Receipt.TerminalOutcome != "kept" || keepResp.Receipt.StandingWatchID != keepResp.StandingWatch.WatchID {
		t.Fatalf("expected kept receipt naming standing watch, got %+v", keepResp)
	}
	replay := env.doJSON(t, http.MethodPost, keepURL, request)
	var retried wire.KeepWatchResponse
	testutil.FailErr(t, "decode retried Keep", json.Unmarshal(replay.Body.Bytes(), &retried))
	if replay.Code != http.StatusOK || retried.Receipt.StandingWatchID != keepResp.StandingWatch.WatchID || retried.StandingWatch.DailyRunCap != 8 || retried.StandingWatch.AllowUnpriced {
		t.Fatalf("retry result: %d %+v", replay.Code, retried)
	}
	if len(keepResp.StandingWatch.Conditions) != 1 || keepResp.StandingWatch.Conditions[0].EveryMinutes == nil || *keepResp.StandingWatch.Conditions[0].EveryMinutes != 15 {
		t.Fatalf("expected delay_ms converted to every_minutes=15, got %+v", keepResp.StandingWatch.Conditions)
	}

	resp2, reader2, cancel2 := openProjectWatchSSE(t, baseURL, proj.ID, lastCursor)
	defer func() {
		cancel2()
		_ = resp2.Body.Close()
	}()
	var replayed []wire.WatchEvent
	for range 3 {
		_, ev := readNextWatchUpdatedEnvelope(t, reader2)
		replayed = append(replayed, ev)
	}
	if replayed[0].WatchID != draftRec.WatchID || replayed[0].Revision < 2 {
		t.Fatalf("unexpected first replayed event: %+v", replayed[0])
	}
	if replayed[1].WatchID != plainRec.WatchID || replayed[1].Revision < 2 {
		t.Fatalf("unexpected second replayed event: %+v", replayed[1])
	}
	if replayed[2].WatchID != keepResp.StandingWatch.WatchID || replayed[2].OwnerKind != "person" || replayed[2].Revision != 1 {
		t.Fatalf("unexpected third replayed event: %+v", replayed[2])
	}

	// Recover final receipts via GET /v1/sessions/{id}/watches/{handle} after reconnect.
	for _, tc := range []struct {
		handle      string
		wantOutcome string
		wantKeptID  string
	}{
		{handle: draftRec.Handle, wantOutcome: "dismissed"},
		{handle: plainRec.Handle, wantOutcome: "kept", wantKeptID: keepResp.StandingWatch.WatchID},
	} {
		getRec := env.doJSON(t, http.MethodGet, "/v1/sessions/"+sess.ID+"/watches/"+tc.handle, nil)
		if getRec.Code != http.StatusOK {
			t.Fatalf("getWatch(%s) status=%d body=%s", tc.handle, getRec.Code, getRec.Body.String())
		}
		var aw wire.AgentWatch
		testutil.FailErr(t, "decode agent watch", json.Unmarshal(getRec.Body.Bytes(), &aw))
		if aw.FinalReceipt == nil || aw.FinalReceipt.TerminalOutcome != tc.wantOutcome || aw.FinalReceipt.StandingWatchID != tc.wantKeptID {
			t.Fatalf("recovered receipt for %s = %+v, want outcome=%s standing=%s", tc.handle, aw.FinalReceipt, tc.wantOutcome, tc.wantKeptID)
		}
	}

	// Also verify listWatches returns all 4 session watches.
	listSess := env.doJSON(t, http.MethodGet, "/v1/sessions/"+sess.ID+"/watches", nil)
	if listSess.Code != http.StatusOK {
		t.Fatalf("listWatches status=%d body=%s", listSess.Code, listSess.Body.String())
	}
	var sessWatches wire.AgentWatchListResponse
	testutil.FailErr(t, "decode session watches", json.Unmarshal(listSess.Body.Bytes(), &sessWatches))
	if len(sessWatches.Watches) != 4 {
		t.Fatalf("expected 4 session watches, got %d", len(sessWatches.Watches))
	}
}

func chiRouteRequest(ctx context.Context, method, path string, body any, params map[string]string) *http.Request {
	var buf *bytes.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		buf = bytes.NewReader(raw)
	} else {
		buf = bytes.NewReader(nil)
	}
	req := httptest.NewRequestWithContext(ctx, method, path, buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rctx := chi.NewRouteContext()
	for k, v := range params {
		rctx.URLParams.Add(k, v)
	}
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
}
