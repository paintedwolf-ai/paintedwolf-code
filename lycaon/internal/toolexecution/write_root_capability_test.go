package toolexecution

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestWriteRootPreflightUsesCompiledCapability(t *testing.T) {
	for _, tool := range []string{"command", "terminal_open", "catalog_tool"} {
		for _, enabled := range []bool{false, true} {
			root := t.TempDir()
			calls := 0
			executor := func() *Executor {
				e := NewExecutor(nil, nil, "")
				e.Boundary.writeRootPreflight = func(_ context.Context, gotTool string, _ map[string]any, _ tools.ToolContext, gotRoot string) (PathPreflightResult, error) {
					calls++
					if gotTool != tool || gotRoot != root {
						t.Fatalf("preflight = %q, %q; want %q, %q", gotTool, gotRoot, tool, root)
					}
					return PathPreflightResult{Authorized: true}, nil
				}
				return e
			}()
			tc := tools.ToolContext{}
			if enabled {
				tc.Invocation.Contract.Capabilities = toolcontract.CapabilityWriteRoot
			}
			err := executor.Boundary.preflightWriteRoot(t.Context(), tool, map[string]any{
				"capability_request": map[string]any{"write_root": root},
			}, &tc)
			testutil.FailErr(t, "preflight "+tool, err)
			if (calls == 1) != enabled {
				t.Fatalf("%s capability=%v called preflight %d times", tool, enabled, calls)
			}
		}
	}
}

func TestTerminalWriteRootCannotAuthorizeInstructionChanges(t *testing.T) {
	executor := func() *Executor {
		e := NewExecutor(nil, nil, "")
		e.Boundary.writeRootPreflight = func(context.Context, string, map[string]any, tools.ToolContext, string) (PathPreflightResult, error) {
			t.Fatal("instruction changes reached ordinary write-root authorization")
			return PathPreflightResult{Authorized: true}, nil
		}
		return e
	}()
	project := t.TempDir()
	contract, ok := toolcontract.Lookup("terminal_open")
	if !ok {
		t.Fatal("compiled terminal contract unavailable")
	}
	tc := tools.ToolContext{
		Invocation: tools.Invocation{Contract: contract},
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: project, IsPrimary: true}},
			ActiveRootID: "root"},
	}
	err := executor.Boundary.preflightWriteRoot(t.Context(), "terminal_open", map[string]any{
		"capability_request": map[string]any{"write_root": filepath.Join(project, "AGENTS.md")},
	}, &tc)
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.PolicyWriteRequiresCommand {
		t.Fatalf("terminal policy write = %v, want policy-write refusal", err)
	}
	if len(tc.Files.PolicyWriteGrants) != 0 {
		t.Fatal("refused terminal received policy-write authority")
	}
}

func TestRedirectReviewRefreshesAnExistingNarrowGrant(t *testing.T) {
	parent := t.TempDir()
	target := filepath.Join(parent, "result")
	e := NewExecutor(nil, nil, "")
	e.Boundary.SetSessionWriteRootOverlay(func(context.Context, string, string) []string { return []string{target} })
	e.Boundary.SetWriteRootPreflight(func(context.Context, string, map[string]any, tools.ToolContext, string) (PathPreflightResult, error) {
		t.Fatal("redirect asked for a broader root")
		return PathPreflightResult{}, nil
	})
	subject, err := pathgrant.OutputRedirectSubject(target)
	testutil.FailErr(t, "redirect subject", err)
	tc, err := e.Boundary.ReviewRedirectRoot(t.Context(), tools.ToolContext{}, "redirect-effect", ">", subject)
	testutil.FailErr(t, "refresh grant", err)
	if len(tc.Files.GrantedWriteRoots) != 1 || tc.Files.GrantedWriteRoots[0] != target {
		t.Fatalf("refreshed grants = %v", tc.Files.GrantedWriteRoots)
	}
}

func TestRedirectReviewKeepsExactWriteGrantThroughSpawn(t *testing.T) {
	parent := pathgrant.Canonical(t.TempDir())
	target := filepath.Join(parent, "result")
	e := NewExecutor(nil, nil, "")
	e.Boundary.SetPathGrantsSource(func(string, string) []pathgrant.Path {
		return []pathgrant.Path{{Path: target, Access: pathgrant.AccessWrite}}
	})
	calls := 0
	e.Boundary.SetWriteRootPreflight(func(context.Context, string, map[string]any, tools.ToolContext, string) (PathPreflightResult, error) {
		calls++
		return PathPreflightResult{}, nil
	})
	write := func(path string) pathgrant.Subject {
		return pathgrant.Subject{Path: path, Access: pathgrant.AccessWrite}
	}
	tc, err := e.Boundary.ReviewRedirectRoot(t.Context(), tools.ToolContext{}, "redirect-effect", ">", write(target))
	testutil.FailErr(t, "review exact grant", err)
	req, reject := tools.ConfineRequestForSpawn(t.Context(), tc, nil)
	if reject != nil || len(req.GrantedWriteRoots) != 0 || !slices.Equal(req.GrantedWriteFiles, []string{target}) {
		t.Fatalf("spawn scope roots=%v files=%v reject=%+v", req.GrantedWriteRoots, req.GrantedWriteFiles, reject)
	}
	if calls != 0 {
		t.Fatal("exact target unexpectedly asked for broader authority")
	}
	_, _ = e.Boundary.ReviewRedirectRoot(t.Context(), tc, "other-effect", ">", write(filepath.Join(parent, "sibling")))
	if calls != 1 {
		t.Fatal("sibling must request independent authority")
	}
}

func TestRedirectReviewCarriesSingleUseApprovalIntoSpawn(t *testing.T) {
	parent := pathgrant.Canonical(t.TempDir())
	target := filepath.Join(parent, "result")
	e := NewExecutor(nil, nil, "")
	e.Boundary.SetPathGrantsSource(func(string, string) []pathgrant.Path { return nil })
	e.Boundary.SetWriteRootPreflight(func(context.Context, string, map[string]any, tools.ToolContext, string) (PathPreflightResult, error) {
		return PathPreflightResult{
			Authorized: true,
			FileAccess: []pathgrant.Path{{Path: target, Access: pathgrant.AccessWrite}},
		}, nil
	})
	tc, err := e.Boundary.ReviewRedirectRoot(t.Context(), tools.ToolContext{}, "redirect-effect", ">", pathgrant.Subject{Path: target, Access: pathgrant.AccessWrite})
	testutil.FailErr(t, "review single-use write", err)
	req, reject := tools.ConfineRequestForSpawn(t.Context(), tc, nil)
	if reject != nil || !slices.Equal(req.GrantedWriteFiles, []string{target}) {
		t.Fatalf("spawn files=%v reject=%+v", req.GrantedWriteFiles, reject)
	}
	tc.BeginInvocation()
	if req, _ := tools.ConfineRequestForSpawn(t.Context(), tc, nil); len(req.GrantedWriteFiles) != 0 {
		t.Fatalf("next call inherited single-use write: %v", req.GrantedWriteFiles)
	}
	if len(tc.Files.ExplicitWriteTargets) != 0 {
		t.Fatalf("BeginInvocation did not clear ExplicitWriteTargets: %+v", tc.Files.ExplicitWriteTargets)
	}
}

func TestPreflightWriteRootCapturesExplicitTargetsAndClearsAcrossInvocations(t *testing.T) {
	base := fspath.CanonicalPath(t.TempDir())
	existingDir := filepath.Join(base, "existing-dir")
	testutil.FailErr(t, "mkdir existing", os.MkdirAll(existingDir, 0o700))
	absentDir := filepath.Join(base, "absent-dir")
	absentFile := filepath.Join(base, "absent.log")

	e := NewExecutor(nil, nil, "")
	e.Boundary.SetWriteRootPreflight(func(_ context.Context, _ string, _ map[string]any, _ tools.ToolContext, root string) (PathPreflightResult, error) {
		entry := root
		if root == absentDir {
			entry += "/"
		}
		subj, err := pathgrant.CapabilityRequestSubject(entry, pathgrant.AccessWrite)
		if err != nil {
			return PathPreflightResult{}, err
		}
		// Ambiently writable targets return Authorized: true with nil FileAccess
		// and a populated ValidatedSubject.
		return PathPreflightResult{Authorized: true, ValidatedSubject: &subj}, nil
	})
	tc := tools.ToolContext{}
	tc.Invocation.Contract.Capabilities = toolcontract.CapabilityWriteRoot
	err := e.Boundary.preflightWriteRoot(t.Context(), "command", map[string]any{
		"capability_request": map[string]any{
			"write_root": []any{existingDir, absentDir + "/", absentFile},
		},
	}, &tc)
	testutil.FailErr(t, "preflightWriteRoot", err)

	want := map[string]bool{
		existingDir: false,
		absentDir:   false,
		absentFile:  true,
	}
	if len(tc.Files.ExplicitWriteTargets) != len(want) {
		t.Fatalf("ExplicitWriteTargets = %+v, want %d targets", tc.Files.ExplicitWriteTargets, len(want))
	}
	for _, got := range tc.Files.ExplicitWriteTargets {
		wantExact, ok := want[got.Path]
		if !ok || got.ExactFile != wantExact {
			t.Fatalf("target %+v unexpected (want ExactFile=%v)", got, wantExact)
		}
	}

	// Child context inside the same program inherits ExplicitWriteTargets.
	child := freshProgramOwnerContext("command", tc.Invocation.Contract, "exec-1", "proj-1", "sess-1", tc)
	if len(child.Files.ExplicitWriteTargets) != len(want) {
		t.Fatalf("child ExplicitWriteTargets = %+v, want inherited %d", child.Files.ExplicitWriteTargets, len(want))
	}

	// Next top-level invocation clears ExplicitWriteTargets (no leakage).
	tc.BeginInvocation()
	if len(tc.Files.ExplicitWriteTargets) != 0 {
		t.Fatalf("ExplicitWriteTargets leaked after BeginInvocation: %+v", tc.Files.ExplicitWriteTargets)
	}

	// Missing ValidatedSubject must never synthesize an ExplicitWriteTarget from raw input.
	e.Boundary.SetWriteRootPreflight(func(context.Context, string, map[string]any, tools.ToolContext, string) (PathPreflightResult, error) {
		return PathPreflightResult{Authorized: true}, nil
	})
	testutil.FailErr(t, "preflightWriteRoot missing subject", e.Boundary.preflightWriteRoot(t.Context(), "command", map[string]any{
		"capability_request": map[string]any{"write_root": existingDir},
	}, &tc))
	if len(tc.Files.ExplicitWriteTargets) != 0 {
		t.Fatalf("missing ValidatedSubject synthesized ExplicitWriteTargets: %+v", tc.Files.ExplicitWriteTargets)
	}

	// Denied preflight must not record ExplicitWriteTargets.
	e.Boundary.SetWriteRootPreflight(func(context.Context, string, map[string]any, tools.ToolContext, string) (PathPreflightResult, error) {
		return PathPreflightResult{Authorized: false}, nil
	})
	if err := e.Boundary.preflightWriteRoot(t.Context(), "command", map[string]any{
		"capability_request": map[string]any{"write_root": existingDir},
	}, &tc); err == nil {
		t.Fatal("denied preflight unexpectedly succeeded")
	}
	if len(tc.Files.ExplicitWriteTargets) != 0 {
		t.Fatalf("denied preflight recorded ExplicitWriteTargets: %+v", tc.Files.ExplicitWriteTargets)
	}
}
