//go:build unix

package toolhost

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pathreads"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/watch/commandrun"
	"github.com/lycaon/lycaon/pkg/api"
)

var repeatKey = []byte("key of one command")

type repeatFixture struct {
	*programtest.Fixture
	clock *programtest.ManualClock
}

func newRepeatFixture(t *testing.T) repeatFixture {
	t.Helper()
	f := repeatFixture{newComposedProgramFixture(t), programtest.NewManualClock()}
	f.Runtime.Clock = f.clock
	testutil.FailErr(t, "write b.txt", os.WriteFile(filepath.Join(f.Dir, "b.txt"), []byte("two\none\n"), 0o600))
	return f
}

func (f repeatFixture) repeat(t *testing.T, ctx context.Context, source string) commandrun.Ran {
	t.Helper()
	var ran commandrun.Ran
	_, err := f.Invoke(t, ctx, "command", map[string]any{"command": source}, func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
		ran = command.Repeater{Programs: f.Runtime}.Run(ctx, repeatKey, source, "", tc)
		return "", nil
	})
	testutil.FailErr(t, "open a receipt", err)
	return ran
}

// A run that starts by itself ends as the agent's own run of the same command.
func TestRepeatedCommandEndsAsTheAgentsOwnRun(t *testing.T) {
	for _, source := range []string{
		"cat b.txt",
		"sort < b.txt | head -n 1",
		"cat missing.txt",
		"grep -q three b.txt || echo none; exit 3",
		"for f in *.txt; do wc -l \"$f\"; done",
	} {
		t.Run(source, func(t *testing.T) {
			f := newRepeatFixture(t)
			own, _ := f.RunToCompletion(t, source)
			ran := f.repeat(t, t.Context(), source)
			if ran.Outcome != commandrun.OutcomeCompleted {
				t.Fatalf("outcome = %s, want completed", ran.Outcome)
			}
			want := commandrun.Result{ExitStatus: own.Status}
			var err error
			want.StdoutDigest, err = commandrun.Digest(repeatKey, commandrun.Stdout, strings.NewReader(own.Stdout), int64(len(own.Stdout)))
			testutil.FailErr(t, "digest stdout", err)
			want.StderrDigest, err = commandrun.Digest(repeatKey, commandrun.Stderr, strings.NewReader(own.Stderr), int64(len(own.Stderr)))
			testutil.FailErr(t, "digest stderr", err)
			if *ran.Result != want {
				t.Fatalf("result = %+v, want %+v for the agent's %+v", *ran.Result, want, own)
			}
		})
	}
}

// Whatever a repeated command holds, it changes no file, leaves nothing
// running, and has no result unless it ran to its end.
func TestRepeatedCommandOnlyReads(t *testing.T) {
	for _, tt := range []struct {
		name, source string
		want         commandrun.Outcome
		// during happens when the command reads b.txt.
		during func(f repeatFixture, cancel context.CancelFunc)
	}{
		{name: "redirection", source: "cat b.txt > new.txt", want: commandrun.OutcomeCeiling},
		{name: "removal", source: "rm b.txt", want: commandrun.OutcomeCeiling},
		{name: "installed program", source: "./tool", want: commandrun.OutcomeCeiling},
		{name: "after a refusal it could ignore", source: "rm b.txt || true; cat b.txt", want: commandrun.OutcomeCeiling},
		{name: "syntax", source: "cat 'b.txt", want: commandrun.OutcomeRefused},
		{name: "job left behind", source: "sleep 60 & cat b.txt", want: commandrun.OutcomeCompleted},
		{
			name: "too long", source: "cat b.txt; sleep 60", want: commandrun.OutcomeResourceLimit,
			during: func(f repeatFixture, _ context.CancelFunc) { f.clock.Advance(toolcontract.ProgramInlineWait) },
		},
		{
			name: "canceled", source: "cat b.txt; sleep 60", want: commandrun.OutcomeCanceled,
			during: func(_ repeatFixture, cancel context.CancelFunc) { cancel() },
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newRepeatFixture(t)
			testutil.FailErr(t, "write tool", os.WriteFile(filepath.Join(f.Dir, "tool"), []byte("#!/bin/sh\ntouch ran\n"), 0o700)) //nolint:gosec // The test needs a program to refuse.
			before := folderContent(t, f.Dir)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ran := f.repeat(t, pathreads.WithObserver(ctx, func(_ pathreads.Kind, path string) error {
				if tt.during != nil && filepath.Base(path) == "b.txt" {
					tt.during(f, cancel)
				}
				return nil
			}), tt.source)
			if ran.Outcome != tt.want || (ran.Result != nil) != (tt.want == commandrun.OutcomeCompleted) {
				t.Fatalf("run = %+v, want %s", ran, tt.want)
			}
			if after := folderContent(t, f.Dir); !slices.EqualFunc(before, after, bytes.Equal) {
				t.Fatalf("folder = %q, want %q", after, before)
			}
			for _, state := range f.Programs(t) {
				if state == string(api.CommandProgramStateRunning) {
					t.Fatal("a program is still running")
				}
			}
			if stopped := f.Runtime.Supervisor.Stop(f.Session); len(stopped) > 0 {
				t.Fatalf("programs %v are still supervised", stopped)
			}
		})
	}
}

func folderContent(t *testing.T, dir string) [][]byte {
	t.Helper()
	entries, err := os.ReadDir(dir)
	testutil.FailErr(t, "list folder", err)
	var out [][]byte
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		testutil.FailErr(t, "read "+entry.Name(), err)
		out = append(out, append([]byte(entry.Name()+"\n"), data...))
	}
	return out
}

// Every way to a result that no path stands for is told to who follows the run.
func TestRepeatedCommandTellsWhatItsResultDependsOn(t *testing.T) {
	const files, repository, unfollowed = "files", "repository", "unfollowed"
	for source, want := range map[string]string{
		"cat b.txt; [[ -f b.txt ]] && stat -c %Y b.txt": files,
		"jq -n '1'":                              files,
		"jq -n 'def now: 1; now'":                files,
		"awk 'BEGIN { srand(1); print rand() }'": files,
		"find . -newermt 2020-01-01":             files,
		"git status":                             repository,
		"jq -n now":                              unfollowed,
		"jq -n '$ENV.HOME'":                      unfollowed,
		"yq -n now":                              unfollowed,
		"awk 'BEGIN { srand() }'":                unfollowed,
		"find . -newermt yesterday":              unfollowed,
		"find . -mmin -5":                        unfollowed,
		"ls -lu":                                 unfollowed,
		"stat b.txt":                             unfollowed,
		"stat -c %X b.txt":                       unfollowed,
		"diff -u - b.txt < b.txt":                unfollowed,
		"eval date":                              unfollowed,
		"timeout 5 date":                         unfollowed,
		"time cat b.txt":                         unfollowed,
		"echo +%s | xargs date":                  unfollowed,
	} {
		t.Run(source, func(t *testing.T) {
			f := newRepeatFixture(t)
			var reads pathreads.Set
			f.repeat(t, pathreads.WithObserver(t.Context(), reads.Add), source)
			got := files
			if reads.Repository() {
				got = repository
			}
			if !reads.Complete() {
				got = unfollowed
			}
			if got != want {
				t.Fatalf("depends on %s, want %s", got, want)
			}
		})
	}
}

// A repeated test run sees the edit that ended its last run's answer, and knows
// every file that a later edit could change it through.
func TestRepeatedPytestFollowsWhatItImports(t *testing.T) {
	image, err := portablepython.DiscoverImageDir()
	if err != nil && os.Getenv("PW_REQUIRE_NATIVE_QUAL") != "1" {
		t.Skip("staged portable Python image unavailable")
	}
	testutil.FailErr(t, "discover portable Python image", err)
	service, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{ImageDir: image, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "open portable Python", err)
	t.Cleanup(func() { testutil.FailErr(t, "close portable Python", service.Close(t.Context())) })
	f := newRepeatFixture(t)
	f.Runtime.PortablePython = &portablePythonRunner{service: service, boundary: f.Boundary}
	root, err := filepath.EvalSymlinks(f.Dir)
	testutil.FailErr(t, "resolve folder", err)
	write := func(name, content string) {
		t.Helper()
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(root, name), []byte(content), 0o600))
	}
	write("answer.py", "value = 41\n")
	write("test_answer.py", "from answer import value\n\ndef test_answer():\n    assert value == 42\n")
	var digests []string
	for run, status := range []int{1, 0} {
		before := folderContent(t, f.Dir)
		var reads pathreads.Set
		ran := f.repeat(t, pathreads.WithObserver(t.Context(), func(kind pathreads.Kind, path string) error {
			if kind == pathreads.Unknown {
				t.Errorf("run %d reads %q, which nothing follows", run, path)
			}
			return reads.Add(kind, path)
		}), "pytest -q test_answer.py")
		if ran.Outcome != commandrun.OutcomeCompleted || ran.Result == nil || ran.Result.ExitStatus != status {
			t.Fatalf("run %d = %+v, want exit status %d", run, ran, status)
		}
		digests = append(digests, ran.Result.StdoutDigest)
		if !reads.Complete() {
			t.Error("the record of reads is not complete")
		}
		// conftest.py is not there; pytest would read it if it were.
		for _, name := range []string{"answer.py", "test_answer.py", "conftest.py"} {
			if !reads.Written(filepath.Join(root, name)) {
				t.Errorf("run %d does not follow %s", run, name)
			}
		}
		if after := folderContent(t, f.Dir); !slices.EqualFunc(before, after, bytes.Equal) {
			t.Errorf("run %d changed the folder", run)
		}
		write("answer.py", "value = 42\n")
	}
	if digests[0] == digests[1] {
		t.Error("a failing and a passing run have the same output digest")
	}
}
