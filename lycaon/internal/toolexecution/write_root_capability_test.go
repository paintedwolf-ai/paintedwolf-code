package toolexecution

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/pathgrant"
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
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != "POLICY_WRITE_REQUIRES_COMMAND" {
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
	parent := t.TempDir()
	grant := confine.NewProtectedPathGrant(filepath.Join(parent, "result"))
	e := NewExecutor(nil, nil, "")
	e.Boundary.SetSessionExactWriteOverlay(func(context.Context, string, string) []confine.ProtectedPathGrant {
		return []confine.ProtectedPathGrant{grant}
	})
	calls := 0
	e.Boundary.SetWriteRootPreflight(func(context.Context, string, map[string]any, tools.ToolContext, string) (PathPreflightResult, error) {
		calls++
		return PathPreflightResult{}, nil
	})
	tc, err := e.Boundary.ReviewRedirectRoot(t.Context(), tools.ToolContext{}, "redirect-effect", ">", grant.ResolvedPath, parent)
	testutil.FailErr(t, "refresh exact grant", err)
	req, reject := tools.ConfineRequestForSpawn(t.Context(), tc, nil)
	if reject != nil || len(req.GrantedWriteRoots) != 0 || !slices.Equal(req.ProtectedWriteGrants, []confine.ProtectedPathGrant{grant}) {
		t.Fatalf("spawn scope roots=%v exact=%+v reject=%+v", req.GrantedWriteRoots, req.ProtectedWriteGrants, reject)
	}
	if calls != 0 {
		t.Fatal("exact target unexpectedly asked for broader authority")
	}
	_, _ = e.Boundary.ReviewRedirectRoot(t.Context(), tc, "other-effect", ">", filepath.Join(parent, "sibling"), parent)
	if calls != 1 {
		t.Fatal("sibling must request independent authority")
	}
}
