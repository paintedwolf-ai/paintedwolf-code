package hitl_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type spyPathInstaller struct {
	installed []hitl.ApprovalOption
}

func (s *spyPathInstaller) InstallApprovalOption(_ context.Context, _ string, option hitl.ApprovalOption) (func(), error) {
	s.installed = append(s.installed, option)
	return func() {}, nil
}

func testPathAction(sessionID, projectDir string) hitl.ProposedAction {
	return hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Tool: "write", Files: []string{filepath.Join(projectDir, "x")}},
		Scope: hitl.ActionScope{
			ProjectID:     testdbseed.DefaultProjectID,
			ProjectDir:    projectDir,
			SessionID:     sessionID,
			RootSessionID: sessionID,
		},
	}
}

// TestPathAccessPlanInvariantI9RefusesInvalidRungsAndTemplates verifies I9:
// invalid path_rungs or mismatched templates are refused with nothing installed,
// and plan validation refuses non-canonical or over-long paths.
func TestPathAccessPlanInvariantI9RefusesInvalidRungsAndTemplates(t *testing.T) {
	base := pathgrant.Canonical(t.TempDir())
	filePath := filepath.Join(base, "dir", "notes.txt")
	subj, err := pathgrant.FileToolSubject("write", filePath, pathgrant.AccessWrite, nil)
	testutil.FailErr(t, "build file subject", err)

	exactSubj := subj
	exactSubj.Exact = true
	exactSubj.Rungs = []string{subj.Path}

	depth := len(strings.Split(strings.TrimPrefix(subj.Path, "/"), "/"))

	cases := []struct {
		name  string
		subj  pathgrant.Subject
		rungs []int
	}{
		{"negative rung", subj, []int{-1}},
		{"above depth", subj, []int{depth + 1}},
		{"missing entry", subj, nil},
		{"extra entry", subj, []int{0, 0}},
		{"non-zero on exact subject", exactSubj, []int{1}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sqlDB, mgr, sessionID := newTestManager(t)
			ctx := testdbseed.OwnerCaller(t, t.Context(), sqlDB)
			insertSession(t, sqlDB, sessionID)
			installer := &spyPathInstaller{}
			mgr.Authority.SetApprovalAuthorityInstaller(installer)

			action := testPathAction(sessionID, t.TempDir())
			plan, err := hitl.PathAccessPlan([]pathgrant.Subject{tc.subj}, action)
			testutil.FailErr(t, "PathAccessPlan", err)

			resp, err := mgr.RequestCheckpoint(ctx, hitl.CheckpointRequest{
				SessionID:      sessionID,
				Kind:           api.CheckpointKindToolApproval,
				Title:          plan.Subject.Title,
				ToolCallID:     "call-i9",
				ProjectID:      action.Scope.ProjectID,
				Type:           hitl.DecisionTypeApprove,
				ProposedAction: &action,
				ApprovalPlan:   plan,
			})
			testutil.FailErr(t, "RequestCheckpoint", err)

			resolver := hitl.HumanApproval().WithPathRungs(tc.rungs)
			_, err = mgr.Authority.ResolveApprovalOptionBy(ctx, sessionID, resp.CheckpointID, plan.RecommendedOptionID, resolver)
			if !errors.Is(err, hitl.ErrPathRungsInvalid) {
				t.Fatalf("ResolveApprovalOptionBy(%v) err = %v, want ErrPathRungsInvalid", tc.rungs, err)
			}
			if len(installer.installed) != 0 {
				t.Fatalf("nothing may be installed on refusal, got %d", len(installer.installed))
			}
		})
	}

	t.Run("mismatched template access refused by plan validation", func(t *testing.T) {
		action := testPathAction("chat-1", t.TempDir())
		plan, err := hitl.PathAccessPlan([]pathgrant.Subject{subj}, action)
		testutil.FailErr(t, "PathAccessPlan", err)
		for i := range plan.Options {
			if plan.Options[i].Kind == hitl.ApprovalOptionLease {
				plan.Options[i].Authority[0].Grant.Predicate.Path.Access = pathgrant.AccessRead
				break
			}
		}
		if err := plan.Validate(); err == nil {
			t.Fatal("Validate admitted an option whose template access differed from its subject")
		}
	})

	t.Run("non-canonical path refused by plan validation", func(t *testing.T) {
		action := testPathAction("chat-1", t.TempDir())
		plan, err := hitl.PathAccessPlan([]pathgrant.Subject{subj}, action)
		testutil.FailErr(t, "PathAccessPlan", err)
		plan.PathSubjects[0].Path = base + string(filepath.Separator) + "dir" + string(filepath.Separator) + "." + string(filepath.Separator) + "notes.txt"
		if err := plan.Validate(); err == nil {
			t.Fatal("Validate admitted a non-canonical path")
		}
	})

	t.Run("overlong path refused by plan validation", func(t *testing.T) {
		action := testPathAction("chat-1", t.TempDir())
		plan, err := hitl.PathAccessPlan([]pathgrant.Subject{subj}, action)
		testutil.FailErr(t, "PathAccessPlan", err)
		plan.PathSubjects[0].Path = "/" + strings.Repeat("a", pathgrant.MaxCanonicalPathBytes+5)
		if err := plan.Validate(); err == nil {
			t.Fatal("Validate admitted a path exceeding 1023 bytes")
		}
	})
}

// TestPathAccessPlanMaterializesExactAndAncestorRungs verifies that approving
// rung 0 of a file installs Tree=false, rung 1 installs Tree=true on parent,
// and rung 0 of a folder installs Tree=true.
func TestPathAccessPlanMaterializesExactAndAncestorRungs(t *testing.T) {
	base := pathgrant.Canonical(t.TempDir())
	filePath := filepath.Join(base, "dir", "notes.txt")

	for _, tc := range []struct {
		name     string
		folder   bool
		rung     int
		wantPath string
		wantTree bool
	}{
		{"file rung 0", false, 0, filePath, false},
		{"file rung 1 parent", false, 1, filepath.Join(base, "dir"), true},
		{"folder rung 0", true, 0, filepath.Join(base, "dir"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sqlDB, mgr, sessionID := newTestManager(t)
			ctx := testdbseed.OwnerCaller(t, t.Context(), sqlDB)
			insertSession(t, sqlDB, sessionID)
			installer := &spyPathInstaller{}
			mgr.Authority.SetApprovalAuthorityInstaller(installer)

			target := filePath
			tool := "write"
			if tc.folder {
				target = filepath.Join(base, "dir")
				tool = "mkdir"
			}
			subj, err := pathgrant.FileToolSubject(tool, target, pathgrant.AccessWrite, nil)
			testutil.FailErr(t, "FileToolSubject", err)
			action := testPathAction(sessionID, t.TempDir())
			plan, err := hitl.PathAccessPlan([]pathgrant.Subject{subj}, action)
			testutil.FailErr(t, "PathAccessPlan", err)

			resp, err := mgr.RequestCheckpoint(ctx, hitl.CheckpointRequest{
				SessionID:      sessionID,
				Kind:           api.CheckpointKindToolApproval,
				Title:          plan.Subject.Title,
				ToolCallID:     "call-mat",
				ProjectID:      action.Scope.ProjectID,
				Type:           hitl.DecisionTypeApprove,
				ProposedAction: &action,
				ApprovalPlan:   plan,
			})
			testutil.FailErr(t, "RequestCheckpoint", err)

			_, err = mgr.Authority.ResolveApprovalOptionBy(
				ctx, sessionID, resp.CheckpointID, plan.RecommendedOptionID,
				hitl.HumanApproval().WithPathRungs([]int{tc.rung}),
			)
			testutil.FailErr(t, "ResolveApprovalOptionBy", err)
			if len(installer.installed) != 1 {
				t.Fatalf("installed count = %d, want 1", len(installer.installed))
			}
			got := installer.installed[0].Authority[0].Grant.Predicate.Path
			if got == nil || got.Path != tc.wantPath || got.Tree != tc.wantTree || got.Access != pathgrant.AccessWrite {
				t.Fatalf("installed path = %+v, want {Path:%q Access:write Tree:%v}", got, tc.wantPath, tc.wantTree)
			}
		})
	}
}

// TestPathAccessPlanInvariantI3EndToEnd verifies I3 for every InputKind:
// the wire plan's first scope equals the canonical requested path.
func TestPathAccessPlanInvariantI3EndToEnd(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "target.txt")
	testutil.FailErr(t, "seed file", os.WriteFile(file, []byte("ok"), 0o600))
	canonFile := pathgrant.Canonical(file)

	inputs := []struct {
		name string
		req  pathgrant.SubjectRequest
	}{
		{"output_redirect", pathgrant.SubjectRequest{Kind: pathgrant.InputOutputRedirect, Path: file, Access: pathgrant.AccessWrite}},
		{"input_redirect", pathgrant.SubjectRequest{Kind: pathgrant.InputInputRedirect, Path: file, Access: pathgrant.AccessRead}},
		{"file_tool", pathgrant.SubjectRequest{Kind: pathgrant.InputFileTool, Path: file, Access: pathgrant.AccessWrite}},
		{"capability_request", pathgrant.SubjectRequest{Kind: pathgrant.InputCapabilityRequest, Path: file, Access: pathgrant.AccessWrite}},
		{"boundary_refusal", pathgrant.SubjectRequest{Kind: pathgrant.InputBoundaryRefusal, Path: file, Access: pathgrant.AccessRead}},
	}

	for _, tc := range inputs {
		t.Run(tc.name, func(t *testing.T) {
			subj, err := pathgrant.BuildSubject(tc.req)
			testutil.FailErr(t, "BuildSubject", err)
			action := testPathAction("chat-i3", t.TempDir())
			plan, err := hitl.PathAccessPlan([]pathgrant.Subject{subj}, action)
			testutil.FailErr(t, "PathAccessPlan", err)

			if plan.Subject.Kind != hitl.ApprovalSubjectPathAccess {
				t.Fatalf("subject kind = %q, want path_access", plan.Subject.Kind)
			}
			if len(plan.PathSubjects) != 1 || plan.PathSubjects[0].Path != canonFile {
				t.Fatalf("path_subjects = %+v, want [%q]", plan.PathSubjects, canonFile)
			}
		})
	}
}

// TestPathAccessPlanSizeIndependentOfDepth verifies D9 / evidence §6.4:
// a subject at depth 300 has the same options as at depth 2, and its JSON
// grows only by the path's bytes (O(1) options instead of O(depth)).
func TestPathAccessPlanSizeIndependentOfDepth(t *testing.T) {
	depth2 := "/a/b"
	depth300 := strings.Repeat("/a", 300) // 600 bytes <= 1023 MaxCanonicalPathBytes

	subj2, err := pathgrant.FileToolSubject("read", depth2, pathgrant.AccessRead, nil)
	testutil.FailErr(t, "subject depth 2", err)
	subj300, err := pathgrant.FileToolSubject("read", depth300, pathgrant.AccessRead, nil)
	testutil.FailErr(t, "subject depth 300", err)

	action := testPathAction("chat-size", t.TempDir())
	plan2, err := hitl.PathAccessPlan([]pathgrant.Subject{subj2}, action)
	testutil.FailErr(t, "PathAccessPlan depth 2", err)
	plan300, err := hitl.PathAccessPlan([]pathgrant.Subject{subj300}, action)
	testutil.FailErr(t, "PathAccessPlan depth 300", err)

	if len(plan2.Options) != len(plan300.Options) {
		t.Fatalf("option count differs: depth 2 has %d, depth 300 has %d", len(plan2.Options), len(plan300.Options))
	}
	for i := range plan2.Options {
		if plan2.Options[i].ID != plan300.Options[i].ID || plan2.Options[i].Rung != plan300.Options[i].Rung {
			t.Fatalf("option %d differs: %+v vs %+v", i, plan2.Options[i], plan300.Options[i])
		}
	}

	raw2, err := json.Marshal(plan2)
	testutil.FailErr(t, "marshal depth 2", err)
	raw300, err := json.Marshal(plan300)
	testutil.FailErr(t, "marshal depth 300", err)

	// Replacing every occurrence of depth300 with depth2 in raw300 (modulo plan/grant IDs and timestamps)
	// proves the size delta comes strictly from the path's bytes, not extra options.
	pathDelta := len(depth300) - len(depth2)
	count300 := strings.Count(string(raw300), depth300)
	if count300 == 0 {
		t.Fatal("expected depth300 path in marshaled plan")
	}
	gotDelta := len(raw300) - len(raw2)
	wantDelta := count300 * pathDelta
	if diff := gotDelta - wantDelta; diff < -64 || diff > 64 {
		t.Fatalf("JSON size delta = %d bytes, want ~%d (%d occurrences * %d path byte delta); raw2=%d raw300=%d",
			gotDelta, wantDelta, count300, pathDelta, len(raw2), len(raw300))
	}
}

// The deciding person's option shorthand answers a path card at each
// subject's exact path, the narrowest grant the card offers.
func TestResolveApprovalOptionGrantsPathSubjectsExactly(t *testing.T) {
	sqlDB, mgr, sessionID := newTestManager(t)
	ctx := testdbseed.OwnerCaller(t, t.Context(), sqlDB)
	insertSession(t, sqlDB, sessionID)
	installer := &spyPathInstaller{}
	mgr.Authority.SetApprovalAuthorityInstaller(installer)

	base := pathgrant.Canonical(t.TempDir())
	crossing := filepath.Join(base, "dir", "notes.txt")
	action := testPathAction(sessionID, t.TempDir())
	action.Invocation.Files = append(action.Invocation.Files, crossing)
	decision := &gate.Decision{
		Primary: api.GateOutsideRootsWrite,
		File:    &gate.FileTarget{Path: crossing, Mode: gate.ModeWrite, OutsideRoots: true},
	}
	req := hitl.CheckpointRequest{
		SessionID: sessionID, Kind: api.CheckpointKindToolApproval, Title: "Review file access",
		ToolCallID: "call-exact", ProjectID: action.Scope.ProjectID, Type: hitl.DecisionTypeApprove,
		ProposedAction: &action, Decision: decision,
	}
	plan, err := hitl.CompileCheckpointApprovalPlan(req)
	testutil.FailErr(t, "compile filesystem crossing", err)
	resp, err := mgr.RequestCheckpoint(ctx, req)
	testutil.FailErr(t, "RequestCheckpoint", err)

	// Resolution must use only the stored subject.
	decision.File = nil
	action.Invocation.Files = nil

	var lease string
	for _, option := range plan.Options {
		if option.Kind == hitl.ApprovalOptionLease && !option.Disabled {
			lease = option.ID
			break
		}
	}
	_, err = mgr.Authority.ResolveApprovalOption(ctx, sessionID, resp.CheckpointID, lease)
	testutil.FailErr(t, "ResolveApprovalOption", err)
	if len(installer.installed) != 1 {
		t.Fatalf("installed %d options, want 1", len(installer.installed))
	}
	var granted []string
	for _, delta := range installer.installed[0].Authority {
		if delta.Grant != nil && delta.Grant.Predicate.Path != nil {
			if p := delta.Grant.Predicate.Path; p.Access != pathgrant.AccessWrite || p.Tree {
				t.Fatalf("reloaded grant changed scope: %+v", p)
			}
			granted = append(granted, delta.Grant.Predicate.Path.Path)
		}
	}
	if len(granted) != 1 || granted[0] != crossing {
		t.Fatalf("granted paths = %v, want exactly %q", granted, crossing)
	}
}

func TestPathAccessPlanPreservesRequestedSpellingAtRungZeroAndClearsOnWiden(t *testing.T) {
	realParent := t.TempDir()
	resolvedParent, err := filepath.EvalSymlinks(realParent)
	testutil.FailErr(t, "resolve real parent", err)
	realDir := filepath.Join(realParent, "nested")
	testutil.FailErr(t, "create nested dir", os.MkdirAll(realDir, 0o755))
	aliasParent := filepath.Join(t.TempDir(), "alias")
	testutil.FailErr(t, "create alias symlink", os.Symlink(realParent, aliasParent))
	aliasedFile := filepath.Join(aliasParent, "nested", "notes.txt")
	wantCanonical := filepath.Join(resolvedParent, "nested", "notes.txt")

	for _, tc := range []struct {
		name         string
		rung         int
		wantPath     string
		wantApproved string
	}{
		{name: "rung 0 preserves granted spelling", rung: 0, wantPath: wantCanonical, wantApproved: aliasedFile},
		{name: "widened rung clears child spelling", rung: 1, wantPath: filepath.Join(resolvedParent, "nested"), wantApproved: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sqlDB, mgr, sessionID := newTestManager(t)
			ctx := testdbseed.OwnerCaller(t, t.Context(), sqlDB)
			insertSession(t, sqlDB, sessionID)
			installer := &spyPathInstaller{}
			mgr.Authority.SetApprovalAuthorityInstaller(installer)

			subj, err := pathgrant.FileToolSubject("write", aliasedFile, pathgrant.AccessWrite, nil)
			testutil.FailErr(t, "build aliased file subject", err)
			action := testPathAction(sessionID, t.TempDir())
			plan, err := hitl.PathAccessPlan([]pathgrant.Subject{subj}, action)
			testutil.FailErr(t, "PathAccessPlan", err)
			resp, err := mgr.RequestCheckpoint(ctx, hitl.CheckpointRequest{
				SessionID: sessionID, Kind: api.CheckpointKindToolApproval, Title: plan.Subject.Title,
				ToolCallID: "call-alias", ProjectID: action.Scope.ProjectID, Type: hitl.DecisionTypeApprove,
				ProposedAction: &action, ApprovalPlan: plan,
			})
			testutil.FailErr(t, "RequestCheckpoint", err)

			var lease string
			var offeredGrant *hitl.ApprovalGrant
			for _, option := range plan.Options {
				if option.Kind == hitl.ApprovalOptionLease && !option.Disabled {
					lease = option.ID
					if len(option.Authority) == 1 {
						offeredGrant = option.Authority[0].Grant
					}
					break
				}
			}
			// Verify the offered lease template retains the requested symlink spelling
			// before ResolveApprovalOptionBy runs its rung-0 restoration.
			if offeredGrant == nil || offeredGrant.Predicate.Path == nil ||
				offeredGrant.Predicate.Path.Path != wantCanonical || offeredGrant.ApprovedPath != aliasedFile {
				t.Fatalf("offered lease grant = %+v, want path=%q approved=%q", offeredGrant, wantCanonical, aliasedFile)
			}
			_, err = mgr.Authority.ResolveApprovalOptionBy(ctx, sessionID, resp.CheckpointID, lease, hitl.HumanApproval().WithPathRungs([]int{tc.rung}))
			testutil.FailErr(t, "ResolveApprovalOptionBy", err)
			if len(installer.installed) != 1 || len(installer.installed[0].Authority) != 1 || installer.installed[0].Authority[0].Grant == nil {
				t.Fatalf("unexpected installed option: %+v", installer.installed)
			}
			g := installer.installed[0].Authority[0].Grant
			if g.Predicate.Path == nil || g.Predicate.Path.Path != tc.wantPath || g.ApprovedPath != tc.wantApproved {
				t.Fatalf("grant path=%+v approved=%q, want path=%q approved=%q", g.Predicate.Path, g.ApprovedPath, tc.wantPath, tc.wantApproved)
			}
		})
	}
}
