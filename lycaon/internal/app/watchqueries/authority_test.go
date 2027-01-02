package watchqueries

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/app/execution"
	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/security"
	appsessions "github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretmatch"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// owners are the parts of the application that a recipient's rights come from.
type owners struct {
	storage   *persistence.Runtime
	sessions  *appsessions.Runtime
	execution execution.Runtime
	security  *security.Runtime
}

// Authority is re-read at every disclosure: a narrowed grant changes the
// fingerprint, a missing owner is an outage, and a deleted session is revoked.
func TestWatchRouteFollowsLiveAuthority(t *testing.T) {
	ctx := t.Context()
	store, err := db.OpenWithOptions(ctx, filepath.Join(t.TempDir(), "auth.db"), db.UpgradeHooks{}, db.StoreOptions{FastTestSync: true})
	if err != nil {
		t.Fatalf("db.OpenWithOptions: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	sessions := sessionstore.NewSQL(store)
	projects := project.NewSQLRegistry(store)
	testdbseed.InsertProject(t, store, testdbseed.DefaultProjectID)
	testdbseed.InsertProjectRoot(t, store, testdbseed.DefaultProjectID, t.TempDir())

	sess, err := sessions.Sessions.Create(ctx, wire.CreateSessionRequest{
		ProjectID: testdbseed.DefaultProjectID,
		Posture:   wire.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	matcher, err := secretmatch.BuildMatcher()
	if err != nil {
		t.Fatalf("BuildMatcher: %v", err)
	}

	var profMu sync.Mutex
	liveProfile := sandbox.ToolProfile{
		ID:             "coordinator",
		Tools:          map[string]bool{"command": true},
		CommandEffects: toolcontract.AllCommandEffects(),
	}
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{liveProfile})
	boundary.SetProfileSource(func(_ context.Context, _ string) []sandbox.ToolProfile {
		profMu.Lock()
		defer profMu.Unlock()
		return []sandbox.ToolProfile{liveProfile}
	})

	recipients := func(b *owners) *Recipients {
		return NewRecipients(b.storage, b.sessions, b.execution, b.security, nil)
	}
	b := &owners{
		sessions:  &appsessions.Runtime{},
		storage:   &persistence.Runtime{Database: store, Sessions: sessions, Projects: projects},
		security:  &security.Runtime{Matcher: nil},
		execution: execution.Runtime{Host: &toolhost.Runtime{Boundary: boundary}},
	}
	retained := queryengine.NewSQLRetainedBodyStore(store, watch.RealClock{}, func(c context.Context, s string) (string, error) {
		return recipients(b).screen(c, s)
	})
	if _, err := retained.StoreRetainedRows(ctx, store, "w-1", "r-1", []queryengine.Row{{
		Values:      []sqlshape.ParamValue{sqlshape.TextParam("ghp_1234567890abcdefghijklmnopqrstuvwxyz1234")},
		Persistable: true,
	}}, time.Now().UTC().Add(time.Hour)); !errors.Is(err, queryengine.ErrScreeningUnavailable) {
		t.Fatalf("expected ErrScreeningUnavailable when Matcher is nil, got %v", err)
	}

	testutil.FailErr(t, "store the subscription whose rows are kept", queryengine.NewSQLStore(store, retained).RegisterAtomic(ctx, &queryengine.Subscription{
		WatchID: "w-1", Handle: "w_1", State: queryengine.StateArmed,
		Route:    queryengine.RouteContext{ProjectID: testdbseed.DefaultProjectID, SessionID: sess.ID},
		Request:  sqlshape.AnalyzeRequest{SQL: "SELECT 1", Mode: sqlshape.ModeSatisfied},
		Analysis: &sqlshape.Analysis{NormalizedSQL: "SELECT 1", Mode: sqlshape.ModeSatisfied},
	}, nil, func() error { return nil }))
	b.security.Matcher = matcher
	secret := "ghp_Kg5FiiXSE4tj3gDONnze6GMypjsxsCu09Aq3"
	rh, err := retained.StoreRetainedRows(ctx, store, "w-1", "r-2", []queryengine.Row{{
		Values:      []sqlshape.ParamValue{sqlshape.TextParam("token=" + secret)},
		Persistable: true,
	}}, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("StoreRetainedRows with matcher: %v", err)
	}
	loaded, err := retained.LoadRetainedRows(ctx, rh)
	if err != nil || len(loaded) != 1 || loaded[0].Values[0].Text == "token="+secret {
		t.Fatalf("expected redacted text, got %+v err=%v", loaded, err)
	}

	baseRoute := queryengine.RouteContext{
		ProjectID:             testdbseed.DefaultProjectID,
		SessionID:             sess.ID,
		OwnerID:               sess.ID,
		Role:                  "coordinator",
		VisibilityFingerprint: "stale-stored-fp",
	}
	live1, err := recipients(b).route(ctx, baseRoute)
	if err != nil || live1.VisibilityFingerprint == "" || live1.VisibilityFingerprint == "stale-stored-fp" {
		t.Fatalf("route(1): %+v err=%v", live1, err)
	}
	whole := liveProfile
	noReads, err := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	testutil.FailErr(t, "effects without a read", err)
	for what, narrow := range map[string]func(*sandbox.ToolProfile){
		"files of one folder":  func(p *sandbox.ToolProfile) { p.ReadGlobs = []string{"docs/**"} },
		"no sqlite3":           func(p *sandbox.ToolProfile) { p.DenyTools = []string{toolcontract.SessionDatabaseCommand()} },
		"no read-only command": func(p *sandbox.ToolProfile) { p.CommandEffects = noReads },
	} {
		profMu.Lock()
		liveProfile = whole
		narrow(&liveProfile)
		profMu.Unlock()
		live, err := recipients(b).route(ctx, baseRoute)
		testutil.FailErr(t, "route of a profile with "+what, err)
		if live.VisibilityFingerprint == live1.VisibilityFingerprint {
			t.Errorf("a profile with %s sees what the whole profile sees", what)
		}
	}
	profMu.Lock()
	liveProfile = whole
	profMu.Unlock()
	for _, mode := range []wire.SessionMode{wire.SessionModeAsk, wire.SessionModeAgent} {
		_, err := sessions.Sessions.SetMode(ctx, sess.ID, mode)
		testutil.FailErr(t, "set the mode", err)
		live, err := recipients(b).route(ctx, baseRoute)
		testutil.FailErr(t, "route in mode "+string(mode), err)
		if same := live.VisibilityFingerprint == live1.VisibilityFingerprint; same != (mode == wire.SessionModeAgent) {
			t.Errorf("mode %s sees what agent mode sees: %t", mode, same)
		}
	}

	profMu.Lock()
	liveProfile = whole
	liveProfile.Records = []recordrelations.Kind{recordrelations.CoordinationKind}
	liveProfile.CommandScope = recordrelations.CommandScopeRecords
	profMu.Unlock()

	live2, err := recipients(b).route(ctx, baseRoute)
	if err != nil || live2.VisibilityFingerprint == live1.VisibilityFingerprint {
		t.Fatalf("expected same-ID profile grant narrowing to change VisibilityFingerprint: err=%v", err)
	}
	eval := newEvaluator(evaluatorConfig{
		hostDB: store,
		liveResolve: func(ctx context.Context, sub *queryengine.Subscription) (queryengine.RouteContext, error) {
			return recipients(b).route(ctx, sub.Route)
		},
	})
	if ok, err := eval.ValidateBasis(ctx, live1, queryengine.EvalSnapshot{VisibilityFingerprint: live1.VisibilityFingerprint}); err != nil || ok {
		t.Fatalf("expected ValidateBasis to reject narrowed profile grants, got ok=%v err=%v", ok, err)
	}

	bNoSessions := *b
	bNoSessions.storage = &persistence.Runtime{Database: store, Projects: projects}
	if _, err := recipients(&bNoSessions).route(ctx, live1); !errors.Is(err, queryengine.ErrAuthorityOutage) {
		t.Fatalf("expected ErrAuthorityOutage when session owner is nil, got %v", err)
	}
	bNoGrants := *b
	bNoGrants.execution = execution.Runtime{}
	if _, err := recipients(&bNoGrants).route(ctx, live1); !errors.Is(err, queryengine.ErrAuthorityOutage) {
		t.Fatalf("expected ErrAuthorityOutage when grant owner is nil, got %v", err)
	}

	if err := sessions.Sessions.Delete(ctx, sess.ID); err != nil {
		t.Fatalf("delete session: %v", err)
	}
	if _, err := recipients(b).route(ctx, baseRoute); !errors.Is(err, queryengine.ErrAuthorityRevoked) {
		t.Fatalf("expected ErrAuthorityRevoked for deleted session, got %v", err)
	}

	canceledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	if _, err := recipients(b).route(canceledCtx, baseRoute); !errors.Is(err, queryengine.ErrAuthorityOutage) {
		t.Fatalf("expected ErrAuthorityOutage on canceled DB lookup, got %v", err)
	}
}

// The hashes a watch keeps are compared after a restart, so their key stays.
func TestTheWatchKeyOutlivesTheHost(t *testing.T) {
	directory := t.TempDir()
	first, err := (&watchKeys{directory: directory}).HostWatchKey(t.Context())
	testutil.FailErr(t, "first host", err)
	second, err := (&watchKeys{directory: directory}).HostWatchKey(t.Context())
	testutil.FailErr(t, "second host", err)
	other, err := (&watchKeys{directory: t.TempDir()}).HostWatchKey(t.Context())
	testutil.FailErr(t, "another profile", err)
	if !slices.Equal(first, second) || slices.Equal(first, other) {
		t.Fatal("the key does not belong to the profile")
	}
}
