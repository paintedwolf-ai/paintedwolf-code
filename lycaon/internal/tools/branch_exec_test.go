package tools_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

type validatingBranchWorkspace struct {
	err error
}

func (b validatingBranchWorkspace) ValidateMeta(context.Context) error        { return b.err }
func (validatingBranchWorkspace) EnsureParents(context.Context, string) error { return nil }

func TestValidateWorkerBranchChecksMetadata(t *testing.T) {
	want := errors.New("invalid branch metadata")
	err := tools.ValidateWorkerBranch(context.Background(), tools.ToolContext{
		Source: tools.InvocationSource{WorkerBranchRoot: t.TempDir(),
			BranchWorkspace: validatingBranchWorkspace{err: want}},
	})
	if !errors.Is(err, want) {
		t.Fatalf("ValidateWorkerBranch error = %v, want %v", err, want)
	}
}

func TestValidateWorkerBranchAllowsCanonicalWorkspace(t *testing.T) {
	testutil.FailErr(t, "ValidateWorkerBranch", tools.ValidateWorkerBranch(context.Background(), tools.ToolContext{}))
}

func TestAgentLaunchAuthorityRechecksBranchAndLiveAction(t *testing.T) {
	ctx := context.Background()
	identity := confine.EgressCommand{SessionID: "session", ToolCallID: "call", ToolName: "terminal_open", CommandLine: "vim notes.txt"}
	branchErr := errors.New("invalid branch metadata")
	branch := tools.ToolContext{Source: tools.InvocationSource{WorkerBranchRoot: t.TempDir(),
		BranchWorkspace: validatingBranchWorkspace{err: branchErr}}}
	bind := func(t *testing.T) *confine.ActionLease {
		lease, err := confine.BindAction(nil, identity)
		testutil.FailErr(t, "BindAction", err)
		return lease
	}
	changed := identity
	changed.CommandLine = "vim other.txt"
	for _, tc := range []struct {
		name     string
		tctx     tools.ToolContext
		lease    func(*testing.T) *confine.ActionLease
		identity confine.EgressCommand
		want     error
		refused  bool
	}{
		{name: "live action", lease: bind, identity: identity},
		{name: "missing action", lease: func(*testing.T) *confine.ActionLease { return nil }, identity: identity, refused: true},
		{name: "closed action", lease: func(t *testing.T) *confine.ActionLease {
			lease := bind(t)
			lease.Close(ctx)
			return lease
		}, identity: identity, refused: true},
		{name: "changed identity", lease: bind, identity: changed, refused: true},
		{name: "invalid branch", tctx: branch, lease: bind, identity: identity, want: branchErr, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tools.AgentCommandLaunch(tc.tctx, "terminal_open", nil, tc.lease(t), tc.identity).CurrentAuthority(ctx)
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("authority error = %v, want %v", err, tc.want)
			}
			if (err != nil) != tc.refused {
				t.Fatalf("authority error = %v, refused want %v", err, tc.refused)
			}
		})
	}
}

type launchObserver struct {
	tools.WorkerWriteCoordinator
	job     string
	settled []bool
}

func (o *launchObserver) BeginWorkerEffect(job string) func(bool) {
	o.job = job
	return func(delivered bool) {
		o.settled = append(o.settled, delivered)
	}
}

func TestWorkerProgramObservesOnlyWritableLaunches(t *testing.T) {
	parentDir := t.TempDir()
	branch := filepath.Join(parentDir, "worker-branch")
	unrelated := t.TempDir()
	own := confine.WorkspaceRoots{OwnRootsOnly: true}
	for _, tc := range []struct {
		name string
		box  *confine.Confinement
		want string
	}{
		{"unconfined", nil, "job"},
		{"host", &confine.Confinement{HostExecution: true}, "job"},
		{"worker", &confine.Confinement{Workspaces: own, Roots: []string{branch}}, "job"},
		{"nested", &confine.Confinement{Workspaces: own, Roots: []string{filepath.Join(branch, "sub")}}, "job"},
		{"file", &confine.Confinement{Workspaces: own, GrantedPaths: confine.GrantedPathSet{WriteFiles: []string{filepath.Join(branch, "new")}}}, "job"},
		{"protected descendant", &confine.Confinement{Workspaces: own, Roots: []string{unrelated}, ProtectedWriteGrants: []confine.ProtectedPathGrant{{ResolvedPath: filepath.Join(branch, "sub", "file")}}}, "job"},
		{"policy descendant", &confine.Confinement{Workspaces: own, Roots: []string{unrelated}, PolicyWriteGrants: []confine.ProtectedPathGrant{{ResolvedPath: filepath.Join(branch, "sub", "file")}}}, "job"},
		{"protected ancestor subtree", &confine.Confinement{Workspaces: own, Roots: []string{unrelated}, ProtectedWriteGrants: []confine.ProtectedPathGrant{{ResolvedPath: parentDir, Subtree: true}}}, "job"},
		{"protected ancestor exact", &confine.Confinement{Workspaces: own, Roots: []string{unrelated}, ProtectedWriteGrants: []confine.ProtectedPathGrant{{ResolvedPath: parentDir, Subtree: false}}}, ""},
		{"policy ancestor subtree", &confine.Confinement{Workspaces: own, Roots: []string{unrelated}, PolicyWriteGrants: []confine.ProtectedPathGrant{{ResolvedPath: parentDir, Subtree: true}}}, "job"},
		{"policy ancestor exact", &confine.Confinement{Workspaces: own, Roots: []string{unrelated}, PolicyWriteGrants: []confine.ProtectedPathGrant{{ResolvedPath: parentDir, Subtree: false}}}, ""},
		{"unrelated protected grant", &confine.Confinement{Workspaces: own, Roots: []string{unrelated}, ProtectedWriteGrants: []confine.ProtectedPathGrant{{ResolvedPath: t.TempDir(), Subtree: true}}}, ""},
		{"unrelated", &confine.Confinement{Workspaces: own, Roots: []string{unrelated}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observer := &launchObserver{}
			worker := tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "job"}, Source: tools.InvocationSource{WorkerBranchRoot: branch, WorkerCoord: observer}}
			launch := tools.AgentCommandLaunch(worker, "terminal_open", tc.box, nil, confine.EgressCommand{})
			finish := launch.BeginWriteAccess(launch.Confinement)
			if observer.job != tc.want {
				t.Fatalf("observed job %q, want %q", observer.job, tc.want)
			}
			if tc.want == "" {
				if finish != nil {
					t.Fatal("non-writable launch returned a non-nil settlement callback")
				}
				return
			}
			if finish == nil {
				t.Fatal("writable launch did not forward BeginWorkerEffect settlement callback")
			}
			finish(true)
			finish(false)
			if len(observer.settled) != 2 || !observer.settled[0] || observer.settled[1] {
				t.Fatalf("forwarded settlement outcomes = %v, want [true false]", observer.settled)
			}
		})
	}
}
