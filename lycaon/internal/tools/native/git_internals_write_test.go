package native

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

func TestWriteGitInternalsDenied(t *testing.T) {
	cases := []struct {
		path  string
		class string
	}{
		{".git/hooks/pre-commit", "hooks"},
		{".git/hooks/post-checkout", "hooks"},
		{".git/config", "config"},
	}
	for _, tc := range cases {
		t.Run("write/"+tc.path, func(t *testing.T) {
			dir := t.TempDir()
			testutil.FailErr(t, "mkdir .git/hooks", os.MkdirAll(filepath.Join(dir, ".git", "hooks"), 0o755))
			tool := &WriteTool{Boundary: nativefixture.Boundary(t)}
			_, err := tool.Apply(context.Background(), WriteInput{Path: tc.path, Content: "#!/bin/sh\n"}, nativefixture.Context(dir))
			var reject *toolrejection.ToolReject
			if !errors.As(err, &reject) || reject.Code != policycode.GitInternalsWriteDenied {
				t.Fatalf("err = %v, want GIT_INTERNALS_WRITE_DENIED", err)
			}
			if reject.Data["class"] != tc.class {
				t.Fatalf("class = %v, want %s", reject.Data["class"], tc.class)
			}
			if _, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(tc.path))); !os.IsNotExist(err) {
				t.Fatalf("refused write left %s: %v", tc.path, err)
			}
		})
		t.Run("overwrite/"+tc.path, func(t *testing.T) {
			dir := t.TempDir()
			abs := filepath.Join(dir, filepath.FromSlash(tc.path))
			testutil.FailErr(t, "mkdir parent", os.MkdirAll(filepath.Dir(abs), 0o755))
			testutil.FailErr(t, "seed file", os.WriteFile(abs, []byte("old\n"), 0o644))
			tool := &WriteTool{Boundary: nativefixture.Boundary(t)}
			_, err := tool.Apply(context.Background(), WriteInput{Path: tc.path, Content: "new\n"}, nativefixture.Context(dir))
			var reject *toolrejection.ToolReject
			if !errors.As(err, &reject) || reject.Code != policycode.GitInternalsWriteDenied {
				t.Fatalf("err = %v, want GIT_INTERNALS_WRITE_DENIED", err)
			}
			if reject.Data["class"] != tc.class {
				t.Fatalf("class = %v, want %s", reject.Data["class"], tc.class)
			}
			kept, err := os.ReadFile(abs)
			testutil.FailErr(t, "read refused file", err)
			if string(kept) != "old\n" {
				t.Fatalf("refused write changed %s to %q", tc.path, kept)
			}
		})
	}
}

func TestWriteGitIndexRequiresNativeGitRoute(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "mkdir .git", os.MkdirAll(filepath.Join(dir, ".git"), 0o755))
	tool := &WriteTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Apply(context.Background(), WriteInput{Path: ".git/index", Content: "not-a-real-index"}, nativefixture.Context(dir))
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.GitInternalsWriteDenied || reject.Data["class"] != "metadata" {
		t.Fatalf("index write did not require the native Git route: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "index")); !os.IsNotExist(err) {
		t.Fatalf("index write had an effect: %v", err)
	}
}

func TestWriteDeniesNestedSubmoduleAndGitMetadata(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "mkdir .git/refs/heads", os.MkdirAll(filepath.Join(dir, ".git", "refs", "heads"), 0o755))
	testutil.FailErr(t, "mkdir sub/.git", os.MkdirAll(filepath.Join(dir, "sub", ".git"), 0o755))
	testutil.FailErr(t, "write .git/HEAD", os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	testutil.FailErr(t, "write sub/.git/HEAD", os.WriteFile(filepath.Join(dir, "sub", ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	testutil.FailErr(t, "write .git/refs/heads/main", os.WriteFile(filepath.Join(dir, ".git", "refs", "heads", "main"), []byte("0123456789abcdef0123456789abcdef01234567\n"), 0o644))

	boundary := nativefixture.Boundary(t)
	tctx := nativefixture.Context(dir)
	writeTool := &WriteTool{Boundary: boundary}

	for _, rel := range []string{"sub/.git/HEAD", ".git/refs/heads/main", ".git"} {
		_, err := writeTool.Apply(context.Background(), WriteInput{Path: rel, Content: "hijack\n"}, tctx)
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Code != policycode.GitInternalsWriteDenied {
			t.Fatalf("write %s: err = %v, want GIT_INTERNALS_WRITE_DENIED", rel, err)
		}
	}
}
