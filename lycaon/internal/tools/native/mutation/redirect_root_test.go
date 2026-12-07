package mutation

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestRedirectBindsOnlyWithAnEffectiveReviewGrant(t *testing.T) {
	h := newHarness(t, nil)
	shared, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve shared temp", err)
	t.Setenv("TMPDIR", shared)
	path := filepath.Join(shared, "output")
	declined := errors.New("declined")
	for _, outcome := range []string{"declined", "grant missing", "approved"} {
		t.Run(outcome, func(t *testing.T) {
			p := h.publication()
			p.ReviewRoot = func(_ context.Context, tc tools.ToolContext, _, operator, target, root string) (tools.ToolContext, error) {
				if operator != ">" || target != path || root != path {
					t.Fatalf("reviewed operator %q, target %q, root %q", operator, target, root)
				}
				if outcome == "declined" {
					return tc, declined
				}
				if outcome == "approved" {
					tc.Files.GrantedWriteRoots = []string{root}
				}
				return tc, nil
			}
			bound, tc, err := p.bindOutput(t.Context(), h.destination(">", path))
			switch outcome {
			case "declined":
				if !errors.Is(err, declined) {
					t.Fatalf("declined redirect returned %v", err)
				}
			case "grant missing":
				if err == nil {
					t.Fatal("redirect bound without the installed root")
				}
			case "approved":
				testutil.FailErr(t, "bind reviewed redirect", err)
				if bound.Resolved.Abs != path || len(tc.Files.GrantedWriteRoots) != 1 || tc.Files.GrantedWriteRoots[0] != path {
					t.Fatalf("bound path %q with grants %v", bound.Resolved.Abs, tc.Files.GrantedWriteRoots)
				}
			}
		})
	}
}

func TestRedirectReviewNamesOutputTargetDirectly(t *testing.T) {
	h := newHarness(t, nil)
	outside, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve outside folder", err)
	file := filepath.Join(outside, "out.txt")

	var gotTarget, gotRoot string
	p := h.publication()
	p.ReviewRoot = func(_ context.Context, tc tools.ToolContext, _, _, target, root string) (tools.ToolContext, error) {
		gotTarget, gotRoot = target, root
		tc.Files.GrantedWriteRoots = []string{root}
		return tc, nil
	}
	dest := h.destination(">", file)
	dest.RequestedWriteRoots = []string{outside}
	_, _, err = p.bindOutput(t.Context(), dest)
	testutil.FailErr(t, "bind reviewed redirect", err)
	if gotTarget != file || gotRoot != file {
		t.Fatalf("ReviewRoot got target=%q root=%q, want both %q", gotTarget, gotRoot, file)
	}
}

func TestRedirectReviewDoesNotOpenHostState(t *testing.T) {
	h := newHarness(t, nil)
	root := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", root)
	called := false
	p := h.publication()
	p.ReviewRoot = func(_ context.Context, tc tools.ToolContext, _, _, _, _ string) (tools.ToolContext, error) {
		called = true
		return tc, nil
	}
	_, _, err := p.bindOutput(t.Context(), h.destination(">", filepath.Join(root, "approvals.yaml")))
	if err == nil {
		t.Fatal("bindOutput allowed host state path")
	}
	if called {
		t.Fatal("ReviewRoot was called for protected host state")
	}
}
