package toolexecution

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// redirectReadGate returns one fixed result and records the action it saw.
type redirectReadGate struct {
	decisionGate
	result *hitl.ApprovalResult
	seen   *hitl.ProposedAction
}

func (redirectReadGate) ReadHolds(context.Context, hitl.ProposedAction) *hitl.ReadHolds {
	return nil
}

func (g redirectReadGate) Evaluate(_ context.Context, action hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	*g.seen = action
	return g.result, nil
}

func TestRedirectReadReviewInstallsOnlyApprovedAccess(t *testing.T) {
	contract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command contract missing")
	}
	allow := func(context.Context, string, map[string]any, tools.ToolContext, string) (PathPreflightResult, error) {
		return PathPreflightResult{Authorized: true}, nil
	}
	decline := func(context.Context, string, map[string]any, tools.ToolContext, string) (PathPreflightResult, error) {
		return PathPreflightResult{DenialCause: isolation.PathDenialUserDeclined}, nil
	}
	ask := &gate.Decision{Primary: api.GateOutsideRootsRead}
	cases := []struct {
		name      string
		noGate    bool
		result    *hitl.ApprovalResult
		preflight ReadPathPreflight
		wantCode  string
		wantCard  bool
	}{
		{name: "no approval gate", noGate: true, preflight: allow, wantCode: policycode.SandboxApprovalUnavailable.String()},
		{name: "enforcement block", result: &hitl.ApprovalResult{Denied: true, DenyCode: policycode.SandboxReadPathDenied}, preflight: allow, wantCode: policycode.SandboxReadPathDenied.String()},
		{name: "declined card", result: &hitl.ApprovalResult{Decision: ask}, preflight: allow, wantCard: true, wantCode: "*"},
		{name: "protected read declined", result: &hitl.ApprovalResult{}, preflight: decline, wantCode: policycode.SandboxReadPathDenied.String()},
		{name: "allowed", result: &hitl.ApprovalResult{}, preflight: allow},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := shortTempDir(t)
			path := filepath.Join(shortTempDir(t), "input.txt")
			access := []pathgrant.Path{{Path: path, Access: pathgrant.AccessRead}}
			if tc.result != nil {
				tc.result.FileAccess = access
			}
			var seen hitl.ProposedAction
			cards := &invariantCheckpointMgr{status: api.CheckpointStatusRejected}
			e := NewExecutor(nil, nil, "implement")
			e.Approvals.checkpointMgr = cards
			if !tc.noGate {
				e.Approvals.approvalGate = redirectReadGate{result: tc.result, seen: &seen}
			}
			e.Boundary.readPathPreflight = tc.preflight
			e.Boundary.sessionReadOverlay = func(context.Context, string, string) []string { return []string{"/leased"} }
			toolCtx := tools.ToolContext{
				Invocation: tools.Invocation{Contract: contract},
				Identity:   tools.InvocationIdentity{SessionID: "chat", ToolCallID: "call-1"},
				Source:     tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
			}
			got, err := e.Boundary.ReviewRedirectRead(t.Context(), toolCtx, tools.RedirectRead{Operator: "<", Path: path, Closed: true})
			if (cards.req.Kind != "") != tc.wantCard {
				t.Fatalf("card raised = %+v, want card %v", cards.req.Kind, tc.wantCard)
			}
			if tc.wantCode != "" {
				var reject *toolrejection.ToolReject
				if err == nil || (tc.wantCode != "*" && (!errors.As(err, &reject) || reject.Code.String() != tc.wantCode)) {
					t.Fatalf("review error = %v, want %s", err, tc.wantCode)
				}
				if slices.Contains(got.Files.SessionReadPaths, path) || len(got.Files.ApprovedFileAccess) != 0 {
					t.Fatalf("refused review installed access: %+v", got.Files)
				}
				return
			}
			if err != nil {
				t.Fatalf("review = %v", err)
			}
			if seen.Presentation.Command != "< "+path || !slices.Equal(seen.Invocation.Files, []string{path}) {
				t.Fatalf("reviewed action = %+v", seen.Invocation)
			}
			if !reflect.DeepEqual(got.Files.ApprovedFileAccess, access) || !slices.Equal(got.Files.SessionReadPaths, []string{"/leased", path}) {
				t.Fatalf("approved access = %+v", got.Files)
			}
		})
	}
}

// The answer about a redirect opens its file again within the statement, unless
// it was a lasting approval, which can be taken back meanwhile.
func TestRepeatedRedirectAsksTheGateForALastingApproval(t *testing.T) {
	contract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command contract missing")
	}
	for name, grants := range map[string][]string{"once": nil, "lasting": {"grant"}} {
		t.Run(name, func(t *testing.T) {
			root, path := shortTempDir(t), filepath.Join(fspath.CanonicalPath(shortTempDir(t)), "input.txt")
			testutil.FailErr(t, "write input", os.WriteFile(path, []byte("x"), 0o600))
			var seen hitl.ProposedAction
			cards := &invariantCheckpointMgr{status: api.CheckpointStatusApproved, result: &hitl.DecisionResult{Approved: true, GrantIDs: grants}}
			e := NewExecutor(nil, nil, "implement")
			e.Approvals.checkpointMgr = cards
			e.Approvals.approvalGate = redirectReadGate{seen: &seen, result: &hitl.ApprovalResult{Decision: &gate.Decision{
				Primary: api.GateOutsideRootsRead, File: &gate.FileTarget{Path: path, Mode: gate.ModeRead, OutsideRoots: true},
			}}}
			tc := tools.ToolContext{
				Invocation: tools.Invocation{Contract: contract},
				Identity:   tools.InvocationIdentity{SessionID: "chat", ToolCallID: "call-1"},
				Source:     tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
			}
			tc.BeginInvocation()
			read := tools.RedirectRead{Operator: "<", Path: path, At: "loop"}
			_, err := e.Boundary.ReviewRedirectRead(t.Context(), tc, read)
			testutil.FailErr(t, "open the first time", err)
			if cards.req.Kind == "" {
				t.Fatal("the first opening raised no card")
			}
			if opened := tc.Files.AdoptProgramReads("loop", toolcontract.ReadUse{}); opened != (grants == nil) {
				t.Errorf("the next opening is allowed without the gate = %v", opened)
			}
		})
	}
}

type ruledReadGate struct {
	redirectReadGate
	covers func(hitl.FoundFile) bool
}

func (g ruledReadGate) ReadHolds(context.Context, hitl.ProposedAction) *hitl.ReadHolds {
	return &hitl.ReadHolds{Ruled: true, Of: func(file hitl.FoundFile) (hitl.HeldRead, bool) {
		if g.covers(file) {
			return hitl.HeldRead{Rule: "rule"}, true
		}
		return hitl.HeldRead{}, false
	}}
}

// An approved file answers for itself, not for a link that leads to it.
func TestOpenedLinkIsJudgedByItsOwnName(t *testing.T) {
	root := fspath.CanonicalPath(shortTempDir(t))
	target, link := filepath.Join(root, "target"), filepath.Join(root, "link")
	testutil.FailErr(t, "write target", os.WriteFile(target, []byte("x"), 0o600))
	testutil.FailErr(t, "write link", os.Symlink(target, link))
	tc := tools.ToolContext{Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"}}
	approved := []pathgrant.Path{{Path: target, Access: pathgrant.AccessRead}}
	for _, test := range []struct {
		ruled, opened string
		asks          bool
	}{{"link", link, true}, {"target", link, false}, {"target", target, false}, {"other", link, false}} {
		var seen hitl.ProposedAction
		e := NewExecutor(nil, nil, "implement")
		e.Approvals.approvalGate = ruledReadGate{
			redirectReadGate: redirectReadGate{result: &hitl.ApprovalResult{}, seen: &seen},
			covers: func(file hitl.FoundFile) bool {
				ruled := filepath.Join(root, test.ruled)
				return file.Entry == ruled || file.Path == ruled
			},
		}
		review, _ := e.Boundary.fileReadReview(t.Context(), "python", nil, tc)
		testutil.FailErr(t, "review", review(t.Context(), approved, tools.FileReads{Paths: []string{test.opened}}))
		if asked := len(seen.Invocation.Files) > 0; asked != test.asks {
			t.Errorf("a rule on %s asks when %s is opened = %v, want %v", test.ruled, filepath.Base(test.opened), asked, test.asks)
		}
	}
}

// Allow once on a folder read must carry the folder's read authority into the
// call's SessionReadPaths and ApprovedFileAccess so opening a file inside the
// folder succeeds, matching Allow for a day.
func TestReadPathAllowOnceCoversFilesInsideApprovedFolder(t *testing.T) {
	dir := fspath.CanonicalPath(t.TempDir())
	fileInside := filepath.Join(dir, "inside.txt")
	testutil.FailErr(t, "write file inside folder", os.WriteFile(fileInside, []byte("ok"), 0o600))

	e := NewExecutor(nil, nil, "")
	e.Boundary.SetSessionReadPathOverlay(func(context.Context, string, string) []string {
		return nil
	})
	e.Boundary.SetReadPathPreflight(func(_ context.Context, _ string, _ map[string]any, _ tools.ToolContext, path string) (PathPreflightResult, error) {
		return PathPreflightResult{
			Authorized: true,
			FileAccess: []pathgrant.Path{{Path: path, Access: pathgrant.AccessRead, Tree: true}},
		}, nil
	})

	contract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command contract missing")
	}
	tc := tools.ToolContext{
		Invocation: tools.Invocation{Contract: contract},
	}
	args := map[string]any{
		"command":            "cat " + fileInside,
		"capability_request": map[string]any{"read_path": []any{dir}},
	}
	_, _, prepared, err := e.ReviewProgramCallCapabilities(t.Context(), "command", "", args, tc)
	testutil.FailErr(t, "prepare invocation with allow-once folder read", err)

	if !slices.Contains(prepared.Files.SessionReadPaths, dir) {
		t.Fatalf("SessionReadPaths = %v, want folder %q included after allow-once", prepared.Files.SessionReadPaths, dir)
	}
	covered := slices.ContainsFunc(prepared.Files.ApprovedFileAccess, func(granted pathgrant.Path) bool {
		return pathgrant.CoversCanonicalTarget(granted, fileInside, pathgrant.AccessRead)
	})
	if !covered {
		t.Fatalf("ApprovedFileAccess = %+v, want folder grant covering %q", prepared.Files.ApprovedFileAccess, fileInside)
	}
}
