package toolcontext

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/limits"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubSessionStore struct {
	sessions map[string]*api.Session
}

func (s stubSessionStore) Get(_ context.Context, id string) (*api.Session, error) {
	sess, ok := s.sessions[id]
	if !ok {
		return nil, errors.New("not found")
	}
	return sess, nil
}

type stubResolverStore struct {
	stubSessionStore
	auth sessionstore.RootAuthority
	err  error
}

func (s stubResolverStore) ResolveEffectiveMode(context.Context, string) (sessionstore.RootAuthority, error) {
	return s.auth, s.err
}

type stubScratchNames struct{}

func (stubScratchNames) NameFor(_ context.Context, sessionID string) (string, bool, error) {
	if sessionID == "" {
		return "", false, nil
	}
	return sessionID, true, nil
}

func (stubScratchNames) SessionFor(_ context.Context, name string) (string, bool, error) {
	if name == "" {
		return "", false, nil
	}
	return name, true, nil
}

func TestServiceScratchExportAccessorAndAuthorizeScratchWrite(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	var nilSvc *Service
	if nilSvc.ScratchExport() != nil {
		t.Fatal("nil Service.ScratchExport must return nil")
	}

	folders := scratch.New(t.TempDir())
	folders.BindNames(stubScratchNames{})
	execMgr := &execution.Lifetime{}
	execMgr.SetScratch(folders)
	limSvc := &limits.Service{}
	exportSvc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), nil)
	dest := scratchexport.Destination{RelPath: "out.json", DisplayPath: "@scratch/out.json"}

	// 1. Nil session store fails closed.
	svcNoStore := New(nil, nil, nil, limSvc, nil, nil, execMgr)
	svcNoStore.SetScratchExport(exportSvc)
	if svcNoStore.ScratchExport() != exportSvc {
		t.Fatal("ScratchExport did not return installed service")
	}
	tcNoStore, err := svcNoStore.Build(ctx, &api.Session{ID: "sess-no-store", Mode: api.SessionModeAgent}, "implementer", inject.Machine{})
	testutil.FailErr(t, "Build with nil store", err)
	if !errors.Is(tcNoStore.Host.AuthorizeScratchWrite(ctx, dest), scratchexport.ErrWriteNotAuthorized) {
		t.Fatal("expected ErrWriteNotAuthorized with nil session store")
	}

	// 2. Store implementing ResolveEffectiveMode: Ask root denies Agent worker,
	// lookup error denies, Agent root allows.
	worker := &api.Session{ID: "worker-1", ParentSessionID: "root-1", Mode: api.SessionModeAgent}
	askStore := stubResolverStore{
		stubSessionStore: stubSessionStore{sessions: map[string]*api.Session{"worker-1": worker}},
		auth:             sessionstore.RootAuthority{RootSessionID: "root-1", Mode: api.SessionModeAsk},
	}
	svcAsk := New(askStore, nil, nil, limSvc, nil, nil, execMgr)
	svcAsk.SetScratchExport(exportSvc)
	tcAsk, err := svcAsk.Build(ctx, worker, "implementer", inject.Machine{})
	testutil.FailErr(t, "Build under Ask root", err)
	if !errors.Is(tcAsk.Host.AuthorizeScratchWrite(ctx, dest), scratchexport.ErrWriteNotAuthorized) {
		t.Fatal("expected Ask root to deny Agent worker scratch write")
	}

	errStore := stubResolverStore{err: errors.New("db unavailable")}
	svcErr := New(errStore, nil, nil, limSvc, nil, nil, execMgr)
	svcErr.SetScratchExport(exportSvc)
	tcErr, err := svcErr.Build(ctx, worker, "implementer", inject.Machine{})
	testutil.FailErr(t, "Build with resolver error", err)
	if !errors.Is(tcErr.Host.AuthorizeScratchWrite(ctx, dest), scratchexport.ErrWriteNotAuthorized) {
		t.Fatal("expected resolver error to fail closed")
	}

	agentStore := stubResolverStore{
		stubSessionStore: stubSessionStore{sessions: map[string]*api.Session{"worker-1": worker}},
		auth:             sessionstore.RootAuthority{RootSessionID: "root-1", Mode: api.SessionModeAgent},
	}
	svcAgent := New(agentStore, nil, nil, limSvc, nil, nil, execMgr)
	svcAgent.SetScratchExport(exportSvc)
	tcAgent, err := svcAgent.Build(ctx, worker, "implementer", inject.Machine{})
	testutil.FailErr(t, "Build under Agent root", err)
	testutil.FailErr(t, "Agent root must allow scratch write", tcAgent.Host.AuthorizeScratchWrite(ctx, dest))

	// 3. Fallback sessiontree.RootID path (store without ResolveEffectiveMode):
	// Ask root denies, missing root denies, Agent root allows.
	fallbackAsk := stubSessionStore{sessions: map[string]*api.Session{
		"root-ask":   {ID: "root-ask", Mode: api.SessionModeAsk},
		"child-ask":  {ID: "child-ask", ParentSessionID: "root-ask", Mode: api.SessionModeAgent},
		"root-agent": {ID: "root-agent", Mode: api.SessionModeAgent},
		"child-ok":   {ID: "child-ok", ParentSessionID: "root-agent", Mode: api.SessionModeAgent},
	}}
	svcFallback := New(fallbackAsk, nil, nil, limSvc, nil, nil, execMgr)
	svcFallback.SetScratchExport(exportSvc)

	tcChildAsk, err := svcFallback.Build(ctx, fallbackAsk.sessions["child-ask"], "implementer", inject.Machine{})
	testutil.FailErr(t, "Build fallback child-ask", err)
	if !errors.Is(tcChildAsk.Host.AuthorizeScratchWrite(ctx, dest), scratchexport.ErrWriteNotAuthorized) {
		t.Fatal("expected fallback Ask root to deny child-ask")
	}

	tcMissing, err := svcFallback.Build(ctx, &api.Session{ID: "missing-sess", Mode: api.SessionModeAgent}, "implementer", inject.Machine{})
	testutil.FailErr(t, "Build fallback missing", err)
	if !errors.Is(tcMissing.Host.AuthorizeScratchWrite(ctx, dest), scratchexport.ErrWriteNotAuthorized) {
		t.Fatal("expected fallback missing root to fail closed")
	}

	tcChildOK, err := svcFallback.Build(ctx, fallbackAsk.sessions["child-ok"], "implementer", inject.Machine{})
	testutil.FailErr(t, "Build fallback child-ok", err)
	testutil.FailErr(t, "fallback Agent root must allow child-ok", tcChildOK.Host.AuthorizeScratchWrite(ctx, dest))
}
