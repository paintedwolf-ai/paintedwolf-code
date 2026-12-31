package native

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every mutating native tool lands an attributed row. A write without one reaches
// the file watcher as an external change, with no session, turn, or pre-image.
func TestEveryMutatingToolRecordsAnAttributedRow(t *testing.T) {
	cases := []struct {
		tool string
		// seed prepares the workspace; run drives the tool.
		seed func(t *testing.T, dir string)
		run  func(t *testing.T, dir string, tctx tools.ToolContext) error
		path string
		op   api.SourceChangeOp
	}{
		{
			tool: "write",
			run: func(t *testing.T, dir string, tctx tools.ToolContext) error {
				_, err := (&WriteTool{Boundary: nativefixture.Boundary(t)}).Apply(context.Background(),
					WriteInput{Path: "a.go", Content: "package a\n"}, tctx)
				return err
			},
			path: "a.go", op: api.SourceChangeOpCreate,
		},
		{
			tool: "overwrite",
			seed: func(t *testing.T, dir string) { seedFile(t, dir, "a.go", "one\ntwo\nthree\n") },
			run: func(t *testing.T, dir string, tctx tools.ToolContext) error {
				_, err := (&WriteTool{Boundary: nativefixture.Boundary(t)}).Apply(context.Background(),
					WriteInput{Path: "a.go", Content: "one\nTWO\nthree\n"}, tctx)
				return err
			},
			path: "a.go", op: api.SourceChangeOpWrite,
		},
		{
			tool: "copy",
			seed: func(t *testing.T, dir string) { seedFile(t, dir, "a.go", "package a\n") },
			run: func(t *testing.T, dir string, tctx tools.ToolContext) error {
				_, err := (&CopyTool{Boundary: nativefixture.Boundary(t)}).Copy(context.Background(),
					CopyInput{Pairs: []FilePair{{From: "a.go", To: "b.go"}}}, tctx)
				return err
			},
			path: "b.go", op: api.SourceChangeOpCreate,
		},
		{
			tool: "move",
			seed: func(t *testing.T, dir string) { seedFile(t, dir, "a.go", "package a\n") },
			run: func(t *testing.T, dir string, tctx tools.ToolContext) error {
				_, err := (&MoveTool{Boundary: nativefixture.Boundary(t)}).Move(context.Background(),
					MoveInput{Pairs: []FilePair{{From: "a.go", To: "b.go"}}}, tctx)
				return err
			},
			path: "b.go", op: api.SourceChangeOpRename,
		},
		{
			tool: "delete",
			seed: func(t *testing.T, dir string) { seedFile(t, dir, "a.go", "package a\n") },
			run: func(t *testing.T, dir string, tctx tools.ToolContext) error {
				_, err := (&DeleteTool{Boundary: nativefixture.Boundary(t)}).Delete(context.Background(),
					DeleteInput{Paths: []string{"a.go"}}, tctx)
				return err
			},
			path: "a.go", op: api.SourceChangeOpDelete,
		},
		{
			// Metadata mutations land as zero-diff write revisions so the
			// review lens still sees the touch.
			tool: "chmod",
			seed: func(t *testing.T, dir string) { seedFile(t, dir, "run.sh", "#!/bin/sh\n") },
			run: func(t *testing.T, dir string, tctx tools.ToolContext) error {
				_, err := (&ChmodTool{Boundary: nativefixture.Boundary(t)}).Chmod(context.Background(),
					[]string{"run.sh"}, "+x", tctx)
				return err
			},
			path: "run.sh", op: api.SourceChangeOpWrite,
		},
		{
			tool: "chown",
			seed: func(t *testing.T, dir string) { seedFile(t, dir, "a.go", "package a\n") },
			run: func(t *testing.T, dir string, tctx tools.ToolContext) error {
				if !(hostos.Host{}).Capabilities().NumericOwnership {
					t.Skip("chown unsupported on this platform")
				}
				_, err := (&ChownTool{Boundary: nativefixture.Boundary(t)}).Chown(context.Background(),
					ChownInput{Paths: []string{"a.go"}, UID: os.Getuid(), GID: os.Getgid()}, tctx)
				return err
			},
			path: "a.go", op: api.SourceChangeOpWrite,
		},
		{
			tool: "times",
			seed: func(t *testing.T, dir string) { seedFile(t, dir, "a.go", "package a\n") },
			run: func(t *testing.T, dir string, tctx tools.ToolContext) error {
				when := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
				_, err := (&TimesTool{Boundary: nativefixture.Boundary(t)}).SetTimes(context.Background(),
					[]string{"a.go"}, &when, &when, tctx)
				return err
			},
			path: "a.go", op: api.SourceChangeOpWrite,
		},
		{
			tool: "mkdir",
			run: func(t *testing.T, dir string, tctx tools.ToolContext) error {
				_, err := (&MkdirTool{Boundary: nativefixture.Boundary(t)}).Mkdir(context.Background(),
					MkdirInput{Paths: []string{"sub"}}, tctx)
				return err
			},
			path: "sub", op: api.SourceChangeOpCreate,
		},
	}

	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			dir := t.TempDir()
			if tc.seed != nil {
				tc.seed(t, dir)
			}
			st := bindLedgerForWrites(t, dir)
			tctx := nativefixture.Context(dir)
			tctx.Identity.ProjectID = "p1"
			tctx.Identity.SessionID = "s1"
			tctx.Identity.UserTurn = 4
			tctx.Identity.ToolCallID = "call_" + tc.tool
			tctx.Source.SourceLedger = st
			tctx.Source.History = tools.SourceHistory{Files: st.History, Comparison: st.Comparisons, Git: st.Git, Authorship: st.Walk}
			tctx.Source.Commands = st.Commands
			tctx.Source.Observations = st.Inventory
			tctx.Source.GitMutations = st.Git
			tctx.Source.SourceMutations = projectsource.NewSourceMutationService(st.LedgerDB(), st)

			testutil.FailErr(t, tc.tool+" tool failed", tc.run(t, dir, tctx))

			// The session lens is the reader's view. A row that missed the
			// session or the turn is a change nothing can show.
			res, err := st.Walk.QueryWalk(t.Context(), "p1",
				sourceledger.Baseline{Kind: sourceledger.BaselineTurn, SessionID: "s1", Turn: 4},
				20, 0, sourceledger.CommitLens{})
			testutil.FailErr(t, "turn lens query failed", err)

			if len(res.Files) != 1 {
				t.Fatalf("%s recorded %d files, want 1 (%s) — lens holds %+v", tc.tool, len(res.Files), tc.path, res.Files)
			}
			found := &res.Files[0]
			if found.RootID != "r1" || found.Path != tc.path {
				t.Fatalf("%s recorded root=%q path=%q, want root=%q path=%q", tc.tool, found.RootID, found.Path, "r1", tc.path)
			}
			if len(found.Effects) != 1 {
				t.Fatalf("%s recorded %d effects for %s, want 1: %+v", tc.tool, len(found.Effects), tc.path, found.Effects)
			}
			for i, row := range found.Effects {
				if row.Op != tc.op {
					t.Fatalf("effects[%d].op = %q, want %q", i, row.Op, tc.op)
				}
				if row.Origin != api.SourceChangeOriginAgent {
					t.Fatalf("effects[%d].origin = %q — an unattributed row is what the watcher writes, not a tool", i, row.Origin)
				}
				if row.ToolCallID != "call_"+tc.tool {
					t.Fatalf("effects[%d].tool_call_id = %q, want the call that wrote it", i, row.ToolCallID)
				}
			}
		})
	}
}

func seedFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	full := filepath.Join(dir, rel)
	testutil.FailErr(t, "mkdir seed", os.MkdirAll(filepath.Dir(full), 0o755))
	testutil.FailErr(t, "seed file", os.WriteFile(full, []byte(content), 0o644))
}

type blueprintObserverFunc func(context.Context, string, string)

func (f blueprintObserverFunc) AfterWrite(ctx context.Context, sessionID, path string) {
	f(ctx, sessionID, path)
}

func TestBlueprintObserverReleaseDrainsCopiedWriteFencing(t *testing.T) {
	entered, canceled, resume, finished := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	oldRelease := SetBlueprintWriteObserver(blueprintObserverFunc(func(ctx context.Context, sessionID, path string) {
		if sessionID != "session" || path != "blueprint.md" {
			t.Errorf("write subject = %q/%q", sessionID, path)
		}
		close(entered)
		<-ctx.Done()
		close(canceled)
		<-resume
	}))
	t.Cleanup(func() { unblock(); testutil.FailErr(t, "drain old blueprint observer", oldRelease(t.Context())) })
	tctx := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: " session "}}
	go func() {
		notifyBlueprintWrite(t.Context(), tctx, "", ".", " blueprint.md ")
		close(finished)
	}()
	<-entered
	var observed []string
	currentRelease := SetBlueprintWriteObserver(blueprintObserverFunc(func(_ context.Context, sessionID, path string) {
		observed = append(observed, sessionID+":"+path)
	}))
	t.Cleanup(func() { testutil.FailErr(t, "drain current blueprint observer", currentRelease(t.Context())) })
	deadline, cancel := context.WithCancel(t.Context())
	cancel()
	if err := oldRelease(deadline); !errors.Is(err, context.Canceled) {
		t.Fatalf("unfinished observer release = %v, want cancellation evidence", err)
	}
	<-canceled
	select {
	case <-finished:
		t.Fatal("release reported drained before the copied write callback returned")
	default:
	}
	notifyBlueprintWrite(t.Context(), tctx, "current.md")
	if len(observed) != 1 || observed[0] != "session:current.md" {
		t.Fatalf("old owner release changed current write fencing: %v", observed)
	}
	unblock()
	<-finished
	testutil.FailErr(t, "retry old observer drain", oldRelease(t.Context()))
	notifyBlueprintWrite(t.Context(), tctx, "next.md")
	if len(observed) != 2 || observed[1] != "session:next.md" {
		t.Fatalf("completed old drain erased replacement: %v", observed)
	}
	testutil.FailErr(t, "release current blueprint observer", currentRelease(t.Context()))
	notifyBlueprintWrite(t.Context(), tctx, "closed.md")
	if len(observed) != 2 {
		t.Fatal("closed owner admitted a new write callback")
	}
}

func TestNativeWriteDeliversActiveBlueprintObserver(t *testing.T) {
	dir := t.TempDir()
	ledger := bindLedgerForWrites(t, dir)
	tctx := nativefixture.Context(dir)
	tctx.Identity.ProjectID, tctx.Identity.SessionID, tctx.Identity.ToolCallID = "p1", "session", "write"
	tctx.Source.SourceLedger = ledger
	tctx.Source.History = tools.SourceHistory{Files: ledger.History, Comparison: ledger.Comparisons, Git: ledger.Git, Authorship: ledger.Walk}
	tctx.Source.Commands, tctx.Source.Observations, tctx.Source.GitMutations = ledger.Commands, ledger.Inventory, ledger.Git
	tctx.Source.SourceMutations = projectsource.NewSourceMutationService(ledger.LedgerDB(), ledger)
	var subjects []string
	release := SetBlueprintWriteObserver(blueprintObserverFunc(func(_ context.Context, sessionID, path string) {
		subjects = append(subjects, sessionID+":"+path)
	}))
	t.Cleanup(func() { testutil.FailErr(t, "release native write observer", release(t.Context())) })
	_, err := (&WriteTool{Boundary: nativefixture.Boundary(t)}).Apply(t.Context(), WriteInput{Path: "blueprint.md", Content: "# Plan"}, tctx)
	testutil.FailErr(t, "write bound blueprint", err)
	if len(subjects) != 1 || subjects[0] != "session:blueprint.md" {
		t.Fatalf("successful native write missed its active blueprint fence: %v", subjects)
	}
}
