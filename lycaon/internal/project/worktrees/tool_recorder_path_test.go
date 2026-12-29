package worktrees_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/project/worktrees"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestResolvePathCheckoutPreservesTrailingSpaceInTargetPath(t *testing.T) {
	t.Parallel()
	_, primary := initGitFixture(t)
	sqlDB := openInventoryStore(t, primary)
	inv := worktrees.New(sqlDB, worktrees.Options{})
	recorder := &worktrees.ToolUsageRecorder{Inventory: inv}

	spaced := filepath.Join(primary, "a ")
	plain := filepath.Join(primary, "a")
	testutil.FailErr(t, "write spaced file", os.WriteFile(spaced, []byte("spaced"), 0o600))
	testutil.FailErr(t, "write plain file", os.WriteFile(plain, []byte("plain"), 0o600))

	gotSpaced, ok := recorder.ResolvePathCheckout(testdbseed.DefaultProjectID, spaced)
	if !ok {
		t.Fatal("expected ResolvePathCheckout to resolve spaced path")
	}
	if gotSpaced.RootRel != "a " {
		t.Fatalf("RootRel = %q, want %q", gotSpaced.RootRel, "a ")
	}

	if _, ok := recorder.ResolvePathCheckout(testdbseed.DefaultProjectID, "   "); ok {
		t.Fatal("expected blank targetPath to be rejected")
	}
}
