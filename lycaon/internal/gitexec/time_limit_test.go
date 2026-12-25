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
	slow := filepath.Join(t.TempDir(), "slow-cmd")
	testutil.FailErr(t, "write slow-cmd", os.WriteFile(slow, []byte("#!/bin/sh\nsleep 1\n"), 0o755))
	e := productionExecution()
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

	opts := Opts{ExtraConfig: []string{"alias.slow-test=!" + shellQuote(slow)}}
	if out, code, err := e.run(t.Context(), dir, []string{"slow-test"}, opts, nil); !errors.Is(err, exec.ErrTimeout) {
		t.Fatalf("a request outlasted its limit: %d %v %s", code, err, out)
	}
	if out, code, err := e.run(begun, dir, []string{"slow-test"}, opts, nil); err != nil || code != 0 {
		t.Fatalf("a change was cut short: %d %v %s", code, err, out)
	}
}
