//go:build integration

package sessioncontracts

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/api/apitest"
	"github.com/lycaon/lycaon/internal/api/capabilityadmin"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	approvalsapi "github.com/lycaon/lycaon/internal/approvals"
	"github.com/lycaon/lycaon/internal/authzcontext"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestCheckpointHandlersListAndResolve(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "chk-api.db")

	reg := project.NewSQLRegistry(sqlDB)
	dir := t.TempDir()
	p, err := projecttest.CreateWithRoot(t.Context(), reg, dir)
	testutil.FailErr(t, "reg.Create failed", err)

	store := store.NewSQL(sqlDB)
	sess, err := store.Sessions.Create(t.Context(), wire.CreateSessionRequest{
		Posture:   wire.SessionPostureBuild,
		ProjectID: p.ID,
	}, p.ID)
	testutil.FailErr(t, "create session in store", err)

	hub := events.NewMemoryHub()
	pub := &events.Publisher{Hub: hub}
	mgr := hitl.NewCheckpoints(hitl.NewSQLStore(sqlDB), pub, authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(sqlDB)}})

	srv := api.NewServer(apitest.Dependencies(t, api.Dependencies{Core: api.CoreDependencies{
		Store: store, Projects: reg, Sessions: session.NewHost(store, session.Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)}, Approvals: api.ApprovalsDependencies{Checkpoints: mgr}}), nil, api.TestAPIToken)

	dec, err := contractfixture.RequestExplicitAPIApprovalCheckpoint(t, mgr, hitl.CheckpointRequest{
		SessionID: sess.ID,
		Kind:      wire.CheckpointKindToolApproval,
		ProposedAction: &hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool: "command",
			},
		},
	})
	testutil.FailErr(t, "mgr.RequestCheckpoint failed", err)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/sessions/"+sess.ID+"/checkpoints", nil)
	req.Header.Set("Authorization", "Bearer "+api.TestAPIToken)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("list status = %d body = %s", w.Code, w.Body.String())
	}
	var res wire.CheckpointListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		testutil.FailErr(t, "unmarshal JSON document", err)
	}
	listed := res.Checkpoints
	if len(listed) != 1 || listed[0].ID != dec.CheckpointID {
		t.Fatalf("listed = %+v", listed)
	}
	if listed[0].ToolApproval == nil || listed[0].ToolApproval.Plan.Presentation.Tool != "command" {
		t.Fatalf("listed tool_approval = %+v", listed[0].ToolApproval)
	}

	contractfixture.AssertCheckpointReadSurfaces(t, srv, sess.ID, dec.CheckpointID)

	body := `{"kind":"tool_approval","action":"approve","option_id":"approve_current_action"}`
	req = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/sessions/"+sess.ID+"/checkpoints/"+dec.CheckpointID, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+api.TestAPIToken)
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("resolve status = %d body = %s", w.Code, w.Body.String())
	}

	req = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/sessions/"+sess.ID+"/checkpoints/unknown", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+api.TestAPIToken)
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown status = %d", w.Code)
	}
}

func TestCheckpointHandlersRejectWithGuidance(t *testing.T) {
	srv, mgr, sess := contractfixture.NewCheckpointHandlerFixture(t)

	dec, err := contractfixture.RequestExplicitAPIApprovalCheckpoint(t, mgr, hitl.CheckpointRequest{
		SessionID: sess.ID,
		Kind:      wire.CheckpointKindToolApproval,
		ProposedAction: &hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool: "write",
				Args: map[string]any{"path": "a.txt"},
			},
		},
	})
	testutil.FailErr(t, "mgr.RequestCheckpoint failed", err)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/sessions/"+sess.ID+"/checkpoints/"+dec.CheckpointID,
		strings.NewReader(`{"kind":"tool_approval","action":"reject","guidance":"Use the read tool instead."}`))
	req.Header.Set("Authorization", "Bearer "+api.TestAPIToken)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("reject status = %d body = %s", w.Code, w.Body.String())
	}
	var rejected wire.CheckpointResponse
	if err := json.Unmarshal(w.Body.Bytes(), &rejected); err != nil {
		testutil.FailErr(t, "unmarshal JSON document", err)
	}
	if rejected.Status != wire.CheckpointStatusRejected {
		t.Fatalf("status = %q want rejected", rejected.Status)
	}
	if rejected.Result["guidance"] != "Use the read tool instead." {
		t.Fatalf("guidance = %#v", rejected.Result["guidance"])
	}
	suppressed, err := mgr.SessionApprovalDenied(t.Context(), sess.ID)
	testutil.FailErr(t, "read approval suppression after redirect", err)
	if suppressed {
		t.Fatal("HTTP rejection guidance did not renew approval review")
	}

}

func TestCheckpointHandlersValidationErrors(t *testing.T) {
	srv, mgr, sess := contractfixture.NewCheckpointHandlerFixture(t)

	dec, err := contractfixture.RequestExplicitAPIApprovalCheckpoint(t, mgr, hitl.CheckpointRequest{
		SessionID: sess.ID,
		Kind:      wire.CheckpointKindToolApproval,
		ProposedAction: &hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool: "command",
			},
		},
	})
	testutil.FailErr(t, "mgr.RequestCheckpoint failed", err)

	cases := []struct {
		name string
		body string
		want int
	}{
		{"invalid action", `{"kind":"tool_approval","action":"maybe"}`, http.StatusBadRequest},
		{"approve without option", `{"kind":"tool_approval","action":"approve"}`, http.StatusBadRequest},
		{"guidance with approve", `{"kind":"tool_approval","action":"approve","guidance":"do something else"}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/sessions/"+sess.ID+"/checkpoints/"+dec.CheckpointID, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+api.TestAPIToken)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
			}
			pending, err := mgr.ListPending(t.Context(), sess.ID, nil)
			if err != nil || len(pending) != 1 || pending[0].ID != dec.CheckpointID {
				t.Fatalf("checkpoint should remain pending after validation error: pending=%v err=%v", pending, err)
			}
		})
	}
}

func TestCheckpointHandlersResolveExactReplay(t *testing.T) {
	srv, mgr, sess := contractfixture.NewCheckpointHandlerFixture(t)

	dec, err := contractfixture.RequestExplicitAPIApprovalCheckpoint(t, mgr, hitl.CheckpointRequest{
		SessionID: sess.ID,
		Kind:      wire.CheckpointKindToolApproval,
		ProposedAction: &hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool: "command",
			},
		},
	})
	testutil.FailErr(t, "mgr.RequestCheckpoint failed", err)
	body := `{"kind":"tool_approval","action":"approve","option_id":"approve_current_action"}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/sessions/"+sess.ID+"/checkpoints/"+dec.CheckpointID, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+api.TestAPIToken)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("first resolve status = %d", w.Code)
	}

	req = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/sessions/"+sess.ID+"/checkpoints/"+dec.CheckpointID, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+api.TestAPIToken)
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("replay resolve status = %d want 200", w.Code)
	}
}

func TestCheckpointGrantOfferCreatesProjectLease(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv(configdir.EnvConfigDir, tmp)
	svc, err := settings.NewService()
	testutil.FailErr(t, "settings.NewService", err)

	sqlDB := testdbfixture.OpenPath(t, filepath.Join(tmp, "chk-grant.db"))

	reg := project.NewSQLRegistry(sqlDB)
	dir := t.TempDir()
	p, err := projecttest.CreateWithRoot(t.Context(), reg, dir)
	testutil.FailErr(t, "CreateWithRoot", err)
	store := store.NewSQL(sqlDB)
	sess, err := store.Sessions.Create(t.Context(), wire.CreateSessionRequest{
		Posture:   wire.SessionPostureBuild,
		ProjectID: p.ID,
	}, p.ID)
	testutil.FailErr(t, "create session", err)

	hub := events.NewMemoryHub()
	pub := &events.Publisher{Hub: hub}
	chkMgr := hitl.NewCheckpoints(hitl.NewSQLStore(sqlDB), pub, authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(sqlDB)}})

	approvals := settings.NewRuleApprovalGate(svc.Approvals, settingstest.EmptySources())
	srv := api.NewServer(apitest.Dependencies(t, api.Dependencies{Core: api.CoreDependencies{
		Store: store, Projects: reg, Sessions: session.NewHost(store, session.Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil),
		Settings: svc}, Host: api.HostDependencies{Events: hub}, Approvals: api.ApprovalsDependencies{Checkpoints: chkMgr, ApprovalGate: approvals}}), nil, api.TestAPIToken)

	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "network",
			Args: map[string]any{"host": "api.example.test"},
		},
		Scope: hitl.ActionScope{
			ProjectID:  p.ID,
			ProjectDir: dir,
			SessionID:  sess.ID,
		},
		Execution: hitl.ActionExecution{
			Contained: hitl.ContainedForRequest(confine.Request{Roots: []string{dir}}),
		},
	}
	decision := &gate.Decision{Primary: wire.GateUserRule, Cited: []gate.Fact{{
		Gate: wire.GateUserRule, Key: "rule.pattern", Value: "api.example.test", Source: "test_fixture",
	}}}
	offers, offerErr := approvals.GrantOffers(action, &hitl.ApprovalResult{Decision: decision})
	testutil.FailErr(t, "build approval offers", offerErr)
	var selected hitl.ApprovalGrantOffer
	for _, offer := range offers {
		if offer.Scope == hitl.ApprovalGrantScopeProject {
			selected = offer
		}
	}
	if selected.ID == "" {
		t.Fatalf("missing project grant offer: %+v", offers)
	}
	dec, err := chkMgr.RequestCheckpoint(t.Context(), hitl.CheckpointRequest{
		SessionID:      sess.ID,
		Kind:           wire.CheckpointKindToolApproval,
		ToolCallID:     "call-grant",
		ProposedAction: &action,
		GrantOffers:    offers,
		Decision:       decision,
	})
	testutil.FailErr(t, "RequestCheckpoint", err)

	body := `{"kind":"tool_approval","action":"approve","option_id":"` + selected.ID + `"}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/sessions/"+sess.ID+"/checkpoints/"+dec.CheckpointID, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+api.TestAPIToken)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("resolve status = %d body = %s", w.Code, w.Body.String())
	}

	listReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/approval-grants?session_id="+sess.ID, nil)
	listReq.Header.Set("Authorization", "Bearer "+api.TestAPIToken)
	listW := httptest.NewRecorder()
	srv.ServeHTTP(listW, listReq)
	if listW.Code != http.StatusOK {
		t.Fatalf("list grants status = %d body = %s", listW.Code, listW.Body.String())
	}
	var grants wire.ApprovalGrantsResponse
	if err := json.Unmarshal(listW.Body.Bytes(), &grants); err != nil {
		testutil.FailErr(t, "decode grants", err)
	}
	found := false
	for _, g := range grants.Grants {
		if g.ID == selected.ID && len(g.Subject.Targets) == 1 && g.Subject.Targets[0].Label == selected.Grant.Predicate.Pattern && g.Scope == wire.ApprovalGrantScopeProject {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected grant %q in %+v", selected.ID, grants.Grants)
	}
}

func TestWriteRootPlanInstallsOneDeviceGrantAndProjectsItsAuthority(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv(configdir.EnvConfigDir, tmp)
	svc, err := settings.NewService()
	testutil.FailErr(t, "settings.NewService", err)

	sqlDB := testdbfixture.OpenPath(t, filepath.Join(tmp, "chk-wr.db"))

	reg := project.NewSQLRegistry(sqlDB)
	projectDir := t.TempDir()
	p, err := projecttest.CreateWithRoot(t.Context(), reg, projectDir)
	testutil.FailErr(t, "CreateWithRoot", err)
	store := store.NewSQL(sqlDB)
	sess, err := store.Sessions.Create(t.Context(), wire.CreateSessionRequest{
		Posture:   wire.SessionPostureBuild,
		ProjectID: p.ID,
	}, p.ID)
	testutil.FailErr(t, "create session", err)

	hub := events.NewMemoryHub()
	pub := &events.Publisher{Hub: hub}
	chkMgr := hitl.NewCheckpoints(hitl.NewSQLStore(sqlDB), pub, authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(sqlDB)}})

	approvals := settings.NewRuleApprovalGate(svc.Approvals, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	writeRootRT := approvalstate.NewSandboxPathGrantRuntime()
	writeRootRT.SetPathGrantsSource(approvals.PathGrants, pathgrant.AccessWrite)
	srv := api.NewServer(apitest.Dependencies(t, api.Dependencies{Core: api.CoreDependencies{
		Store: store, Projects: reg, Sessions: session.NewHost(store, session.Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil),
		Settings: svc}, Host: api.HostDependencies{Events: hub}, Approvals: api.ApprovalsDependencies{Checkpoints: chkMgr, ApprovalGate: approvals,
		Authority: capabilityadmin.Authority{}}}), nil, api.TestAPIToken)

	realRoot := filepath.Join(tmp, "shared-cache")
	testutil.FailErr(t, "create proposed write root", os.MkdirAll(realRoot, 0o755))
	resolvedTmp, err := filepath.EvalSymlinks(tmp)
	testutil.FailErr(t, "resolve fixture parent", err)
	wantRoot := filepath.Join(resolvedTmp, "shared-cache")
	aliasParent := filepath.Join(t.TempDir(), "alias")
	testutil.FailErr(t, "create symlinked ancestor", os.Symlink(tmp, aliasParent))
	proposed := filepath.Join(aliasParent, "shared-cache")
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "write_root",
			Args: map[string]any{"proposed_write_root": proposed},
		},
		Scope: hitl.ActionScope{
			ProjectID:  p.ID,
			ProjectDir: projectDir,
			SessionID:  sess.ID,
		},
		Execution: hitl.ActionExecution{
			Contained: hitl.ContainedForRequest(confine.Request{Roots: []string{projectDir}}),
		},
	}
	_, writeDecision := gate.Evaluate(gate.Facts{
		Stage: gate.StagePreSpawn,
		Ran: gate.ProducerContainment | gate.ProducerDetection | gate.ProducerConsent |
			gate.ProducerFilePath | gate.ProducerLease | gate.ProducerRule,
		UserRules: []gate.UserRule{{Category: "write_root", Pattern: proposed, Subject: proposed}},
	}, gate.PostureLight)
	offers, offerErr := approvals.GrantOffers(action, &hitl.ApprovalResult{Decision: writeDecision})
	testutil.FailErr(t, "build approval offers", offerErr)
	var selected hitl.ApprovalGrantOffer
	for _, offer := range offers {
		if offer.Scope == hitl.ApprovalGrantScopeDevice {
			selected = offer
		}
	}
	if selected.ID == "" {
		t.Fatalf("missing device write-root offer: %+v", offers)
	}
	primaryGate, cited, reasons := hitl.PresentDecision(writeDecision)
	plan, err := hitl.NewApprovalPlanWithPathSubjects(action, hitl.ApprovalStagePreSpawn, hitl.ApprovalSubject{
		Kind: hitl.ApprovalSubjectPathAccess, Title: "Write outside the project",
		Targets: []hitl.ApprovalTarget{{Kind: "path", Label: proposed}},
	}, hitl.ApprovalPresentation{
		Action: "Write outside the project", Impact: "Allow writes under this root.",
		Gate: primaryGate, Cited: cited,
	}, reasons, []hitl.ApprovalOption{hitl.GrantOption(selected)}, []hitl.ApprovalPathSubject{{Path: pathgrant.Canonical(proposed), Requested: proposed, Access: pathgrant.AccessWrite, Folder: true}}, hitl.FaceContext{})
	testutil.FailErr(t, "NewApprovalPlanWithPathSubjects", err)
	dec, err := chkMgr.RequestCheckpoint(t.Context(), hitl.CheckpointRequest{
		SessionID: sess.ID, Kind: wire.CheckpointKindToolApproval, Type: hitl.DecisionTypeApprove,
		ToolCallID: "call-wr", ProposedAction: &action, ApprovalPlan: plan,
	})
	testutil.FailErr(t, "RequestCheckpoint", err)

	body := `{"kind":"tool_approval","action":"approve","option_id":"` + selected.ID + `","path_rungs":[0]}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/sessions/"+sess.ID+"/checkpoints/"+dec.CheckpointID, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+api.TestAPIToken)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("resolve status = %d body = %s", w.Code, w.Body.String())
	}

	if roots := writeRootRT.SessionWriteRoots(sess.ID, p.ID); len(roots) != 1 || roots[0] != wantRoot {
		t.Fatalf("projected write roots = %v, want [%s]", roots, wantRoot)
	}
	if grants := approvals.PathGrants("", p.ID); len(grants) != 1 || grants[0].Path != wantRoot {
		t.Fatalf("PathGrants = %+v want [%s]", grants, wantRoot)
	}

	listReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/approval-grants", nil)
	listReq.Header.Set("Authorization", "Bearer "+api.TestAPIToken)
	listW := httptest.NewRecorder()
	srv.ServeHTTP(listW, listReq)
	if listW.Code != http.StatusOK {
		t.Fatalf("list grants status = %d body = %s", listW.Code, listW.Body.String())
	}
	var grants wire.ApprovalGrantsResponse
	if err := json.Unmarshal(listW.Body.Bytes(), &grants); err != nil {
		testutil.FailErr(t, "decode grants", err)
	}
	if len(grants.Grants) != 1 {
		t.Fatalf("expected one path grant, got %+v", grants.Grants)
	}
	grant := grants.Grants[0]
	if grant.ID == "" || grant.Scope != wire.ApprovalGrantScopeDevice || grant.Category != wire.ApprovalGrantCategoryPath ||
		len(grant.Subject.Targets) != 1 {
		t.Fatalf("expected one durable path grant, got %+v", grant)
	}
	if d := grant.Subject.Targets[0].Details; grant.Subject.Title != proposed || grant.Subject.Targets[0].Label != proposed ||
		d["path"] != proposed || d["resolved_path"] != wantRoot || d["access"] != "write" || d["tree"] != true {
		t.Fatalf("path grant subject = %+v, want granted %q resolving to %q", grant.Subject, proposed, wantRoot)
	}
	assertReloadedAliasGrantStaysPinned(t, tmp, p.ID, aliasParent, proposed, wantRoot)

	revokeBody := `{"ids":["` + grant.ID + `"]}`
	revokeReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/approval-grants/revoke", strings.NewReader(revokeBody))
	revokeReq.Header.Set("Authorization", "Bearer "+api.TestAPIToken)
	revokeReq.Header.Set("Content-Type", "application/json")
	revokeW := httptest.NewRecorder()
	srv.ServeHTTP(revokeW, revokeReq)
	if revokeW.Code != http.StatusOK {
		t.Fatalf("revoke status = %d body = %s", revokeW.Code, revokeW.Body.String())
	}
	if roots := writeRootRT.SessionWriteRoots(sess.ID, p.ID); len(roots) != 0 {
		t.Fatalf("projected write roots after revoke = %v", roots)
	}
	if grants := approvals.PathGrants("", p.ID); len(grants) != 0 {
		t.Fatalf("durable path grants after revoke = %+v", grants)
	}
}

func assertReloadedAliasGrantStaysPinned(t *testing.T, tmp, projectID, aliasParent, proposed, wantRoot string) {
	t.Helper()
	otherDir := filepath.Join(tmp, "retargeted")
	otherTarget := filepath.Join(otherDir, "shared-cache")
	testutil.FailErr(t, "create retargeted dir", os.MkdirAll(otherTarget, 0o755))
	testutil.FailErr(t, "remove original alias", os.Remove(aliasParent))
	testutil.FailErr(t, "retarget alias symlink", os.Symlink(otherDir, aliasParent))

	reloadedSvc, err := settings.NewService()
	testutil.FailErr(t, "reload settings after alias retarget", err)
	reloadedGate := settings.NewRuleApprovalGate(reloadedSvc.Approvals, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	reloadedPaths := reloadedGate.PathGrants("", projectID)
	if len(reloadedPaths) != 1 || reloadedPaths[0].Path != wantRoot ||
		!pathgrant.Covers(reloadedPaths[0], wantRoot, pathgrant.AccessWrite) ||
		pathgrant.Covers(reloadedPaths[0], otherTarget, pathgrant.AccessWrite) ||
		pathgrant.Covers(reloadedPaths[0], proposed, pathgrant.AccessWrite) {
		t.Fatalf("reloaded PathGrants = %+v, want canonical authority pinned to %q only", reloadedPaths, wantRoot)
	}
	reloadedWire := approvalsapi.ApprovalGrants(reloadedGate.ListGrants(""))
	if len(reloadedWire) != 1 {
		t.Fatalf("reloaded wire grants = %+v, want 1", reloadedWire)
	}
	if d := reloadedWire[0].Subject.Targets[0].Details; d["path"] != proposed || d["resolved_path"] != wantRoot {
		t.Fatalf("reloaded display subject = %+v, want granted %q resolving to %q", reloadedWire[0].Subject, proposed, wantRoot)
	}
}

func TestCheckpointRejectsClientAuthoredGrantPredicate(t *testing.T) {
	srv, chkMgr, sess := contractfixture.NewCheckpointHandlerFixture(t)
	dec, err := contractfixture.RequestExplicitAPIApprovalCheckpoint(t, chkMgr, hitl.CheckpointRequest{
		SessionID:  sess.ID,
		Kind:       wire.CheckpointKindToolApproval,
		Type:       hitl.DecisionTypeApprove,
		ToolCallID: "call-client-predicate",
		ProposedAction: &hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool: "write",
			},
		},
	})
	testutil.FailErr(t, "RequestCheckpoint", err)

	body := `{"kind":"tool_approval","action":"approve","grant":{"predicate":{"category":"tool","pattern":"*"}}}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/sessions/"+sess.ID+"/checkpoints/"+dec.CheckpointID, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+api.TestAPIToken)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("client-authored authority status = %d want 400 body = %s", w.Code, w.Body.String())
	}
}

func TestGrandchildCheckpointListedOnRootAndResolvedViaChildSession(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.Open(t, "grandchild-checkpoint-resolve.db")
	store := store.NewSQL(sqlDB)
	reg := project.NewSQLRegistry(sqlDB)
	p, err := projecttest.CreateWithRoot(t.Context(), reg, dir)
	testutil.FailErr(t, "create project", err)

	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	svc, err := settings.NewService()
	testutil.FailErr(t, "new settings service", err)

	root, err := store.Sessions.Create(t.Context(), wire.CreateSessionRequest{
		Posture:   wire.SessionPostureBuild,
		ProjectID: p.ID,
	}, p.ID)
	testutil.FailErr(t, "create root session", err)
	child, err := store.Sessions.CreateChild(t.Context(), root, wire.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create child session", err)
	grandchild, err := store.Sessions.CreateChild(t.Context(), child, wire.SpawnChildRequest{AgentType: "reviewer"})
	testutil.FailErr(t, "create grandchild session", err)

	hub := events.NewMemoryHub()
	pub := &events.Publisher{Hub: hub}
	chkMgr := hitl.NewCheckpoints(hitl.NewSQLStore(sqlDB), pub, authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(sqlDB)}})
	approvals := settings.NewRuleApprovalGate(svc.Approvals, settingstest.EmptySources())
	srv := api.NewServer(apitest.Dependencies(t, api.Dependencies{
		Core: api.CoreDependencies{
			Store: store, Projects: reg,
			Sessions: session.NewHost(store, session.Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil),
			Settings: svc,
		},
		Host:      api.HostDependencies{Events: hub},
		Approvals: api.ApprovalsDependencies{Checkpoints: chkMgr, ApprovalGate: approvals},
	}), nil, api.TestAPIToken)

	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Tool: "network", Args: map[string]any{"host": "api.example.test"}},
		Scope:      hitl.ActionScope{ProjectID: p.ID, ProjectDir: dir, SessionID: grandchild.ID},
		Execution:  hitl.ActionExecution{Contained: hitl.ContainedForRequest(confine.Request{Roots: []string{dir}})},
	}
	decision := &gate.Decision{Primary: wire.GateUserRule, Cited: []gate.Fact{{
		Gate: wire.GateUserRule, Key: "rule.pattern", Value: "api.example.test", Source: "test_fixture",
	}}}
	offers, offerErr := approvals.GrantOffers(action, &hitl.ApprovalResult{Decision: decision})
	testutil.FailErr(t, "build approval offers", offerErr)
	if len(offers) == 0 {
		t.Fatal("the approval gate offered no reusable choices")
	}
	dec, err := chkMgr.RequestCheckpoint(t.Context(), hitl.CheckpointRequest{
		SessionID:      grandchild.ID,
		Kind:           wire.CheckpointKindToolApproval,
		ToolCallID:     "call-grandchild",
		ProposedAction: &action,
		GrantOffers:    offers,
		Decision:       decision,
	})
	testutil.FailErr(t, "RequestCheckpoint", err)

	// 1. Root chat lists family pending checkpoints and receives the grandchild checkpoint.
	listReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/sessions/"+root.ID+"/checkpoints?status=pending&include_children=true", nil)
	listReq.Header.Set("Authorization", "Bearer "+api.TestAPIToken)
	listW := httptest.NewRecorder()
	srv.ServeHTTP(listW, listReq)
	if listW.Code != http.StatusOK {
		t.Fatalf("list checkpoints status = %d body = %s", listW.Code, listW.Body.String())
	}
	var listed wire.CheckpointListResponse
	testutil.FailErr(t, "decode listed checkpoints", json.Unmarshal(listW.Body.Bytes(), &listed))
	if len(listed.Checkpoints) != 1 || listed.Checkpoints[0].ID != dec.CheckpointID || listed.Checkpoints[0].SessionID != grandchild.ID {
		t.Fatalf("listed checkpoints = %+v, want grandchild checkpoint %s on %s", listed.Checkpoints, dec.CheckpointID, grandchild.ID)
	}
	checkpoint := listed.Checkpoints[0]
	if checkpoint.ToolApproval == nil {
		t.Fatal("the listed checkpoint has no approval plan")
	}
	once := hitl.CurrentActionOption()
	options := checkpoint.ToolApproval.Plan.Options
	selected := slices.IndexFunc(options, func(option wire.ApprovalOption) bool {
		return option.ID == once.ID && option.Kind == wire.ApprovalOptionKind(once.Kind) &&
			option.Rung == wire.ApprovalOptionRung(once.Rung) && !option.Disabled
	})
	if selected < 0 {
		t.Fatalf("the listed checkpoint has no selectable one-use option: %+v", options)
	}

	// 2. Resolve via the returned checkpoint.session_id as the root chat's person.
	body := `{"kind":"tool_approval","action":"approve","option_id":"` + options[selected].ID + `"}`
	resReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/sessions/"+checkpoint.SessionID+"/checkpoints/"+checkpoint.ID, strings.NewReader(body))
	resReq.Header.Set("Authorization", "Bearer "+api.TestAPIToken)
	resReq.Header.Set("Content-Type", "application/json")
	resW := httptest.NewRecorder()
	srv.ServeHTTP(resW, resReq)
	if resW.Code != http.StatusOK {
		t.Fatalf("resolve grandchild checkpoint status = %d body = %s", resW.Code, resW.Body.String())
	}
	var resolved wire.CheckpointResponse
	testutil.FailErr(t, "decode resolved checkpoint", json.Unmarshal(resW.Body.Bytes(), &resolved))
	if resolved.Status != wire.CheckpointStatusApproved || resolved.ID != dec.CheckpointID || resolved.SessionID != grandchild.ID {
		t.Fatalf("resolved checkpoint = %+v, want approved checkpoint %s on %s", resolved, dec.CheckpointID, grandchild.ID)
	}
	if resolved.Result["approved"] != true || resolved.Result["grant_ids"] != nil {
		t.Fatalf("one-use approval result = %+v", resolved.Result)
	}
	if grants := approvals.ListGrants(""); len(grants) != 0 {
		t.Fatalf("one-use approval created reusable grants: %+v", grants)
	}
}
