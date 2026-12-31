package mutation

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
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
			p.ReviewRoot = func(_ context.Context, tc tools.ToolContext, _, operator string, subject pathgrant.Subject) (tools.ToolContext, error) {
				if operator != ">" || subject.Path != path || subject.Folder {
					t.Fatalf("reviewed operator %q, subject %+v", operator, subject)
				}
				if outcome == "declined" {
					return tc, declined
				}
				if outcome == "approved" {
					tc.Files.GrantedWriteRoots = []string{subject.Path}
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

func TestRedirectInputBindsOnlyWithAnEffectiveReviewGrant(t *testing.T) {
	h := newHarness(t, nil)
	shared, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve shared temp", err)
	t.Setenv("TMPDIR", shared)
	path := filepath.Join(shared, "input.txt")
	testutil.FailErr(t, "seed input file", os.WriteFile(path, []byte("hello"), 0o600))
	rawPath := shared + string(filepath.Separator) + "." + string(filepath.Separator) + "input.txt"
	declined := errors.New("declined")
	for _, outcome := range []string{"declined", "grant missing", "approved"} {
		t.Run(outcome, func(t *testing.T) {
			p := h.publication()
			p.ReviewRead = func(_ context.Context, tc tools.ToolContext, read tools.RedirectRead) (tools.ToolContext, error) {
				if read.Operator != "<" || read.Path != path {
					t.Fatalf("reviewed operator %q, target %q; want %q", read.Operator, read.Path, path)
				}
				if outcome == "declined" {
					return tc, declined
				}
				if outcome == "approved" {
					tc.Files.ApprovedFileAccess = []pathgrant.Path{{Path: read.Path, Access: pathgrant.AccessRead}}
				}
				return tc, nil
			}
			bound, tc, err := p.bindInput(t.Context(), "<", rawPath, "", toolcontract.ReadUse{})
			switch outcome {
			case "declined":
				if !errors.Is(err, declined) {
					t.Fatalf("declined input redirect returned %v", err)
				}
			case "grant missing":
				if err == nil {
					t.Fatal("input redirect bound without the installed read grant")
				}
			case "approved":
				testutil.FailErr(t, "bind reviewed input redirect", err)
				if bound.Resolved.Abs != path || len(tc.Files.ApprovedFileAccess) != 1 || tc.Files.ApprovedFileAccess[0].Path != path {
					t.Fatalf("bound path %q with grants %v", bound.Resolved.Abs, tc.Files.ApprovedFileAccess)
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

	var got pathgrant.Subject
	p := h.publication()
	p.ReviewRoot = func(_ context.Context, tc tools.ToolContext, _, _ string, subject pathgrant.Subject) (tools.ToolContext, error) {
		got = subject
		tc.Files.GrantedWriteRoots = []string{subject.Path}
		return tc, nil
	}
	dest := h.destination(">", file)
	dest.RequestedWriteRoots = []string{outside}
	_, _, err = p.bindOutput(t.Context(), dest)
	testutil.FailErr(t, "bind reviewed redirect", err)
	if got.Path != file || got.Folder || got.Access != pathgrant.AccessWrite {
		t.Fatalf("ReviewRoot got subject=%+v, want file write %q", got, file)
	}
}

func TestRedirectReviewDoesNotOpenHostState(t *testing.T) {
	h := newHarness(t, nil)
	root := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", root)
	called := false
	p := h.publication()
	p.ReviewRoot = func(_ context.Context, tc tools.ToolContext, _, _ string, _ pathgrant.Subject) (tools.ToolContext, error) {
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

// TestRedirectPathTooLongRefusesBeforeReview verifies D23 for output and input redirects.
func TestRedirectPathTooLongRefusesBeforeReview(t *testing.T) {
	h := newHarness(t, nil)
	base := pathgrant.Canonical(t.TempDir())
	called := false
	p := h.publication()
	p.ReviewRoot = func(_ context.Context, tc tools.ToolContext, _, _ string, _ pathgrant.Subject) (tools.ToolContext, error) {
		called = true
		return tc, nil
	}
	p.ReviewRead = func(_ context.Context, tc tools.ToolContext, _ tools.RedirectRead) (tools.ToolContext, error) {
		called = true
		return tc, nil
	}
	// The path is outside the project as well. It stays refused past our limit and past the
	// system's own, where it has no canonical name.
	for _, limit := range []int{pathgrant.MaxCanonicalPathBytes, 4096} {
		longPath := base
		for len(longPath) <= limit {
			longPath = filepath.Join(longPath, strings.Repeat("a", 100))
		}
		bound, _, err := p.bindOutput(t.Context(), h.destination(">", longPath))
		if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.SandboxPathTooLong || bound.Resolved.Abs != "" {
			t.Fatalf("bindOutput of %d bytes = %+v, %v; want %s", len(longPath), bound.Resolved, err, policycode.SandboxPathTooLong)
		}
		bound, _, err = p.bindInput(t.Context(), "<", longPath, "", toolcontract.ReadUse{})
		if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.SandboxPathTooLong || bound.Resolved.Abs != "" {
			t.Fatalf("bindInput of %d bytes = %+v, %v; want %s", len(longPath), bound.Resolved, err, policycode.SandboxPathTooLong)
		}
	}
	if called {
		t.Fatal("review callback was invoked for an overlong path")
	}
}
