package workerworkspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerTouchFollowsCommitAndKeepsItsRoot(t *testing.T) {
	for _, surface := range []string{toolcontract.SurfaceImplementInvestigate, "implement_dispatch"} {
		t.Run(surface, func(t *testing.T) {
			mgr := New(nil, nil, nil)
			t.Cleanup(mgr.Close)
			tc := tools.ToolContext{
				Identity: tools.InvocationIdentity{WorkerJobID: "job"},
				Turn:     tools.InvocationTurn{TurnSurfaceID: surface},
				Source: tools.InvocationSource{ActiveRootID: "one", Roots: []projectroot.RootRef{
					{ID: "one", IsPrimary: true}, {ID: "two", Label: "other"},
				}},
			}
			path := layeredfs.QualifiedPath{RootID: "two", Rel: "src/foo.go"}
			testutil.FailErr(t, "reserve worker write", mgr.BeforeWorkerWrite(t.Context(), tc, tools.WorkerWriteTarget{RootID: path.RootID, Path: path.Rel}))
			if len(mgr.Touches.Paths("job")) != 0 || resolveObservationLayer(mgr, nil, "job", path, "") != layeredfs.LayerTrunk {
				t.Fatal("reservation marked the file private")
			}
			mgr.AfterWorkerWrite(t.Context(), tc, tools.WorkerFileObservationFacts{RootID: path.RootID, RelPath: path.Rel})
			if got := mgr.Touches.Paths("job"); len(got) != 1 || got[0] != "@other/src/foo.go" || resolveObservationLayer(mgr, nil, "job", path, "") != layeredfs.LayerPrivate {
				t.Fatalf("committed file missing from private layer or paths %v", got)
			}
			path.RootID = "one"
			if resolveObservationLayer(mgr, nil, "job", path, "") != layeredfs.LayerTrunk {
				t.Fatal("a different root inherited this write")
			}
		})
	}
}

func TestBuildTrunkChangeFromRepoEventDigestsRegularFileWithinLimit(t *testing.T) {
	dir := t.TempDir()
	body := []byte("hello worker workspace\n")
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, "hello.txt"), body, 0o600))

	ev := buildTrunkChangeFromRepoEvent("root-1", dir, "hello.txt", repochange.WorktreeChangeContent)
	sum := sha256.Sum256(body)
	wantHash := hex.EncodeToString(sum[:])
	if ev.NewSHA256 != wantHash || ev.NewSize != int64(len(body)) {
		t.Fatalf("trunk change = (sha256=%q size=%d), want (sha256=%q size=%d)", ev.NewSHA256, ev.NewSize, wantHash, len(body))
	}
}

type overlapFixture struct {
	service *Service
	calls   *call.SQLManager
	roots   []projectroot.RootRef
}

// Two chats of one project, the first working in folder A and the second in B.
func newOverlapFixture(t *testing.T) overlapFixture {
	t.Helper()
	database := testdbfixture.OpenPath(t, filepath.Join(t.TempDir(), "overlap.db"))
	f := overlapFixture{service: New(nil, nil, nil), calls: call.NewSQLManager(database)}
	for i, label := range []string{"A", "B"} {
		root := projectroot.RootRef{ID: "root-" + label, Label: label, Path: filepath.Join(t.TempDir(), label), IsPrimary: i == 0}
		testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, root.ID, root.Path)
		chat := "chat-" + label
		testdbseed.InsertSession(t, database, chat, testdbseed.DefaultProjectID)
		_, err := database.ExecContext(t.Context(), "UPDATE project_roots SET label = ? WHERE id = ?", label, root.ID)
		testutil.FailErr(t, "label folder", err)
		_, err = database.ExecContext(t.Context(), "UPDATE sessions SET workspace_root_id = ? WHERE id = ?", root.ID, chat)
		testutil.FailErr(t, "select folder", err)
		f.roots = append(f.roots, root)
	}
	f.service.SetCalls(f.calls)
	return f
}

type overlapWriter struct{ chat, folder, worker, job string }

func (f overlapFixture) context(w overlapWriter) tools.ToolContext {
	return tools.ToolContext{
		Identity: tools.InvocationIdentity{WorkerJobID: w.job, WorkerRecordID: w.worker, HandoffSessionID: "chat-" + w.chat, HandoffAgentID: w.job},
		Source:   tools.InvocationSource{Roots: f.roots, ActiveRootID: "root-" + w.folder},
	}
}

// write commits one file as a worker and returns what the call was told.
func (f overlapFixture) write(t *testing.T, w overlapWriter, path string, told bool) []guidance.RecordOutcomeNotice {
	t.Helper()
	tctx := f.context(w)
	if told {
		tctx.Effects.Out = &tools.ToolInvocationOut{}
	}
	rootID, rel := projectroot.BindWorkerPath(f.roots, tctx.Source.ActiveRootID, path)
	if err := f.service.BeforeWorkerWrite(t.Context(), tctx, tools.WorkerWriteTarget{RootID: rootID, Path: path}); err != nil {
		t.Errorf("reserve %s for %s: %v", path, w.job, err)
		return nil
	}
	f.service.AfterWorkerWrite(t.Context(), tctx, tools.WorkerFileObservationFacts{RootID: rootID, RelPath: rel})
	if !told {
		return nil
	}
	return tctx.Effects.Out.Facts.RecordOutcomeNotices
}

func TestAWorkerIsToldOnceOfAnotherWorkersClaimOnItsFile(t *testing.T) {
	first := overlapWriter{chat: "A", folder: "A", worker: "w-1", job: "job-1"}
	notice := func(path string, conflict call.Conflict) []guidance.RecordOutcomeNotice {
		return []guidance.RecordOutcomeNotice{{Relation: recordrelations.PathReservations, RowID: path, Outcome: conflict.Outcome(), Other: conflict.Nested}}
	}
	for _, tc := range []struct {
		name     string
		second   overlapWriter
		path     string
		released bool
		want     []guidance.RecordOutcomeNotice
	}{
		{name: "same chat", second: overlapWriter{"A", "A", "w-2", "job-2"}, path: "src/shared.go", want: notice("src/shared.go", call.Conflict{Held: true})},
		{name: "another chat in another folder", second: overlapWriter{"B", "B", "w-2", "job-2"}, path: "@A/src/shared.go", want: notice("@A/src/shared.go", call.Conflict{Held: true})},
		{name: "hold released", second: overlapWriter{"A", "A", "w-2", "job-2"}, path: "src/shared.go", released: true, want: notice("src/shared.go", call.Conflict{})},
		{name: "a folder above it from another folder", second: overlapWriter{"B", "B", "w-2", "job-2"}, path: "@A/src", want: notice("@A/src", call.Conflict{Held: true, Nested: "@A/src/shared.go"})},
		{name: "a changed file below it", second: overlapWriter{"B", "B", "w-2", "job-2"}, path: "@A/src", released: true, want: notice("@A/src", call.Conflict{Nested: "@A/src/shared.go"})},
		{name: "same name in another folder", second: overlapWriter{"B", "B", "w-2", "job-2"}, path: "src/shared.go"},
		{name: "a later round of the same worker", second: overlapWriter{"A", "A", "w-1", "job-2"}, path: "src/shared.go", released: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOverlapFixture(t)
			if got := f.write(t, first, "src/shared.go", true); len(got) != 0 {
				t.Fatalf("first writer was told %+v", got)
			}
			if tc.released {
				testutil.FailErr(t, "release", f.calls.Release(t.Context(), "chat-A", []string{"src/shared.go"}, first.job))
			}
			// A call that cannot be told leaves the notice for the next one.
			f.write(t, tc.second, tc.path, false)
			got := f.write(t, tc.second, tc.path, true)
			if !slices.Equal(got, tc.want) || len(guidance.RenderRecordOutcomeNotices(got)) != len(tc.want) {
				t.Fatalf("second writer was told %+v, want %+v", got, tc.want)
			}
			if again := f.write(t, tc.second, tc.path, true); len(again) != 0 {
				t.Fatalf("repeated write was told %+v again", again)
			}
		})
	}
}

func TestOneOfTwoConcurrentWritersIsTold(t *testing.T) {
	f := newOverlapFixture(t)
	for i := range 40 {
		path := fmt.Sprintf("src/shared-%d.go", i)
		var told [2][]guidance.RecordOutcomeNotice
		var writers sync.WaitGroup
		for n, w := range []overlapWriter{{"A", "A", "w-1", "job-1"}, {"A", "A", "w-2", "job-2"}} {
			writers.Go(func() { told[n] = f.write(t, w, path, true) })
		}
		writers.Wait()
		if len(told[0]) == 0 && len(told[1]) == 0 {
			t.Fatalf("neither writer of %s was told", path)
		}
	}
}

func TestAFolderChangeMeetsTheFilesBelowIt(t *testing.T) {
	first, second := overlapWriter{"A", "A", "w-1", "job-1"}, overlapWriter{"A", "A", "w-2", "job-2"}
	for _, tc := range []struct {
		name, held, changed string
		released            bool
		want                *call.Conflict
	}{
		{"folder over a held file", "src/game/rules.go", "src/game", false, &call.Conflict{Held: true, Nested: "src/game/rules.go"}},
		{"file in a held folder", "src/game", "src/game/rules.go", false, &call.Conflict{Held: true, Nested: "src/game"}},
		{"folder over a changed file", "src/game/rules.go", "src/game", true, &call.Conflict{Nested: "src/game/rules.go"}},
		{"file in a changed folder", "src/game", "src/game/rules.go", true, &call.Conflict{Nested: "src/game"}},
		{"folder of a longer name", "src/game2/rules.go", "src/game", false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOverlapFixture(t)
			f.write(t, first, tc.held, true)
			if tc.released {
				testutil.FailErr(t, "release", f.calls.Release(t.Context(), "chat-A", []string{tc.held}, first.job))
			}
			var want []guidance.RecordOutcomeNotice
			if tc.want != nil {
				want = append(want, guidance.RecordOutcomeNotice{Relation: recordrelations.PathReservations, RowID: tc.changed, Outcome: tc.want.Outcome(), Other: tc.want.Nested})
			}
			if got := f.write(t, second, tc.changed, true); !slices.Equal(got, want) {
				t.Fatalf("told %+v, want %+v", got, want)
			}
		})
	}
	for name, tc := range map[string]struct {
		changed string
		want    call.Conflict
	}{
		"the same file":             {"src/game/rules.go", call.Conflict{Unreserved: true}},
		"another file below it":     {"src/game/score.go", call.Conflict{Unreserved: true, Nested: "src/game/score.go"}},
		"a file the holder changed": {"", call.Conflict{}},
	} {
		t.Run("held by one worker, with "+name+" changed by another", func(t *testing.T) {
			f := newOverlapFixture(t)
			own, holder := "src/game", overlapWriter{"A", "A", "w-3", "job-3"}
			if tc.want.Nested == "" {
				own = "src/game/rules.go"
			}
			want := []guidance.RecordOutcomeNotice{{Relation: recordrelations.PathReservations, RowID: own, Outcome: call.Conflict{Held: true}.Outcome()}}
			if tc.changed != "" {
				f.write(t, first, tc.changed, true)
				testutil.FailErr(t, "release", f.calls.Release(t.Context(), "chat-A", []string{tc.changed}, first.job))
				want = append(want, guidance.RecordOutcomeNotice{Relation: recordrelations.PathReservations, RowID: own, Outcome: tc.want.Outcome(), Other: tc.want.Nested})
			}
			f.write(t, holder, own, false)
			if got := f.write(t, second, own, true); !slices.Equal(got, want) {
				t.Fatalf("told %+v, want %+v", got, want)
			}
		})
	}
	t.Run("changed by a job that left nothing to land", func(t *testing.T) {
		f := newOverlapFixture(t)
		ended := &api.WorkerTask{ID: first.job, Status: api.WorkerStatusFailed, MergeStatus: api.WorkerMergeStatusAborted}
		f.service.SetTasks(oneTask{ended})
		f.write(t, first, "src/game.go", true)
		testutil.FailErr(t, "release", f.calls.ReleaseAll(t.Context(), "chat-A", first.job))
		if got := f.write(t, second, "src/game.go", true); len(got) != 0 {
			t.Fatalf("told of changes that are gone: %+v", got)
		}
		ended.MergeStatus = api.WorkerMergeStatusPending
		if got := f.write(t, overlapWriter{"A", "A", "w-3", "job-3"}, "src/game.go", true); len(got) != 2 {
			t.Fatalf("told %+v, want the holder and the waiting change", got)
		}
	})
	t.Run("a folder both make", func(t *testing.T) {
		f := newOverlapFixture(t)
		f.service.AfterWorkerWrite(t.Context(), f.context(first), tools.WorkerFileObservationFacts{RootID: "root-A", RelPath: "gen"})
		if got := f.write(t, second, "gen/part.go", true); len(got) != 0 {
			t.Fatalf("a new folder was taken for a claim: %+v", got)
		}
	})
}

type oneTask struct{ task *api.WorkerTask }

func (o oneTask) Get(id string) (*api.WorkerTask, bool) { return o.task, id == o.task.ID }

func (o oneTask) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	return o.task, id == o.task.ID, nil
}

func TestACallKeepsOnlyTheReservationsOfWhatItChanged(t *testing.T) {
	first := overlapWriter{"A", "A", "w-1", "job-1"}
	const path = "src/game.go"
	target := tools.WorkerWriteTarget{RootID: "root-A", Path: path}
	facts := tools.WorkerFileObservationFacts{RootID: "root-A", RelPath: path}
	for name, tc := range map[string]struct {
		run  func(*testing.T, overlapFixture, func(call string) tools.ToolContext)
		held bool
	}{
		"nothing landed": {func(*testing.T, overlapFixture, func(string) tools.ToolContext) {}, false},
		"landed": {func(t *testing.T, f overlapFixture, in func(string) tools.ToolContext) {
			f.service.AfterWorkerWrite(t.Context(), in("one"), facts)
		}, true},
		"may have landed": {func(_ *testing.T, f overlapFixture, _ func(string) tools.ToolContext) {
			f.service.UnconfirmedWorkerWrite(first.job, "root-A", path)
		}, true},
		"another call is still writing": {func(t *testing.T, f overlapFixture, in func(string) tools.ToolContext) {
			testutil.FailErr(t, "second call", f.service.BeforeWorkerWrite(t.Context(), in("two"), target))
		}, true},
		"landed before and failed again": {func(t *testing.T, f overlapFixture, in func(string) tools.ToolContext) {
			f.service.AfterWorkerWrite(t.Context(), in("two"), facts)
			testutil.FailErr(t, "write again", f.service.BeforeWorkerWrite(t.Context(), in("one"), target))
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOverlapFixture(t)
			in := func(callID string) tools.ToolContext {
				tctx := f.context(first)
				tctx.Identity.ToolCallID = callID
				return tctx
			}
			testutil.FailErr(t, "reserve", f.service.BeforeWorkerWrite(t.Context(), in("one"), target))
			tc.run(t, f, in)
			f.service.EndWorkerCall(t.Context(), in("one"))
			held, err := f.calls.ListActiveReservations(t.Context(), "chat-A")
			testutil.FailErr(t, "list", err)
			if (len(held) == 1) != tc.held {
				t.Fatalf("held after the call: %+v", held)
			}
		})
	}
}
