package gitexec

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Only a change that has begun outlasts the time limit, and it does so with a
// filter that takes longer than any limit. A signature keeps its limit.
func TestATimeLimitNeverEndsAChangeThatHasBegun(t *testing.T) {
	useBundledGit(t)
	dir := t.TempDir()
	initRepo(t, dir)
	testutil.FailErr(t, "route a file to the filter", os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("*.bin filter=lfs\n"), 0o644))
	filter := filepath.Join(t.TempDir(), "slow-filter")
	testutil.FailErr(t, "write filter", os.WriteFile(filter, []byte("#!/bin/sh\nif [ \"$1\" = filter-process ]; then exit 1; fi\nsleep 1\ncat\n"), 0o755))
	e := productionExecution()
	e.lfsPath = func() (string, error) { return filter, nil }
	e.timeLimit = 100 * time.Millisecond

	begun, finish, err := gitstate.BeginMutation(t.Context(), gitstate.Change{Command: "add", Dir: dir}, nil)
	testutil.FailErr(t, "begin", err)
	defer finish()
	own := Opts{Timeout: 100 * time.Millisecond}
	for name, tc := range map[string]struct {
		ctx  context.Context
		opts Opts
		ends bool
	}{
		"a request":                     {ctx: t.Context(), ends: true},
		"a copy":                        {ctx: gitstate.Rehearse(t.Context()), ends: true},
		"a change":                      {ctx: begun},
		"a change with a limit":         {ctx: begun, opts: own},
		"a value added to the change":   {ctx: WithHostPurpose(begun, "test")},
		"a request that asks for a key": {ctx: t.Context(), opts: Opts{HostSign: true}, ends: true},
	} {
		if limit, limited := e.limit(tc.ctx, tc.opts); limited != tc.ends || (limited && limit != e.timeLimit) {
			t.Errorf("%s: limit %v, limited %v, want %v", name, limit, limited, tc.ends)
		}
	}
	if _, limited := e.limit(begun, Opts{HostSign: true}); !limited {
		t.Error("a signed commit has no limit")
	}

	stage := []string{"-c", "filter.lfs.process=", "add", "large.bin"}
	write := func(content string) {
		t.Helper()
		testutil.FailErr(t, "write large.bin", os.WriteFile(filepath.Join(dir, "large.bin"), []byte(content), 0o644))
	}
	write("one\n")
	if out, code, err := e.run(t.Context(), dir, stage, Opts{}, nil); !errors.Is(err, exec.ErrTimeout) {
		t.Fatalf("a request outlasted its limit: %d %v %s", code, err, out)
	}
	if out, code, err := e.run(begun, dir, stage, Opts{}, nil); err != nil || code != 0 {
		t.Fatalf("a change was cut short: %d %v %s", code, err, out)
	}
}
