package privategit

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestAgentRetentionKeepsPackedHistoryAndIndexWithoutRunningRepositoryPrograms(t *testing.T) {
	t.Parallel()
	f := buildRichRepoFixture(t)
	mgr := newTestManager(t, f.tmpDir)
	newMountedViewWithManager(t, mgr, "capture", f.trunkDir)
	ctx := gitexec.AgentEntry(t.Context())
	dir, finish, managed, err := PrepareViewGitOperation(ctx, f.trunkDir, "worker-capture")
	testutil.FailErr(t, "prepare first operation", err)
	if !managed || dir == f.trunkDir {
		t.Fatal("expected an independent worker view")
	}
	gitDir, err := readyPrivateGitDir(mgr, "capture", ".")
	testutil.FailErr(t, "private repository", err)
	run := func(args ...string) string {
		t.Helper()
		flags := []string{"--git-dir=" + gitDir, "--work-tree=" + dir}
		return strings.TrimSpace(gittest.Run(t, dir, append(flags, args...)...))
	}
	path := filepath.Join(dir, "addition")
	testutil.FailErr(t, "create", os.WriteFile(path, []byte("in the pack"), 0o600))
	run("add", "addition")
	run("commit", "-m", "private change")
	head := run("rev-parse", "HEAD")
	run("repack", "-ad")
	testutil.FailErr(t, "edit", os.WriteFile(path, []byte("only in the index"), 0o600))
	run("add", "addition")
	index := run("rev-parse", ":addition")
	for _, oid := range []string{head, index} {
		if mgr.Store().HasObject(oid) {
			t.Fatalf("object already retained before finish: %s", oid)
		}
	}

	monitor := filepath.Join(f.tmpDir, "monitor")
	marker := monitor + ".invoked"
	testutil.FailErr(t, "write monitor", os.WriteFile(monitor, []byte("#!/bin/sh\n: > \"$0.invoked\"\n"), 0o700))
	run("config", "core.fsmonitor", monitor)
	testutil.FailErr(t, "retain worker objects", finish())
	if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("repository monitor ran or marker could not be checked: %v", err)
	}
	_, err = mgr.Store().CollectGarbage(t.Context())
	testutil.FailErr(t, "collect unleased objects", err)
	if !mgr.Store().HasObject(head) || !mgr.Store().HasObject(index) {
		t.Fatal("the view lost its packed commit or staged blob")
	}
}
