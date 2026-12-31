package workerworkspace

import (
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

// write commits one file as a worker and returns what the call was told.
func (f overlapFixture) write(t *testing.T, w overlapWriter, path string, told bool) []guidance.RecordOutcomeNotice {
	t.Helper()
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{WorkerJobID: w.job, WorkerRecordID: w.worker, HandoffSessionID: "chat-" + w.chat, HandoffAgentID: w.job},
		Source:   tools.InvocationSource{Roots: f.roots, ActiveRootID: "root-" + w.folder},
	}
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
	notice := func(path, outcome string) []guidance.RecordOutcomeNotice {
		return []guidance.RecordOutcomeNotice{{Relation: recordrelations.PathReservations, RowID: path, Outcome: outcome}}
	}
	for _, tc := range []struct {
		name     string
		second   overlapWriter
		path     string
		released bool
		want     []guidance.RecordOutcomeNotice
	}{
		{name: "same chat", second: overlapWriter{"A", "A", "w-2", "job-2"}, path: "src/shared.go", want: notice("src/shared.go", reservationBlocked)},
		{name: "another chat in another folder", second: overlapWriter{"B", "B", "w-2", "job-2"}, path: "@A/src/shared.go", want: notice("@A/src/shared.go", reservationBlocked)},
		{name: "hold released", second: overlapWriter{"A", "A", "w-2", "job-2"}, path: "src/shared.go", released: true, want: notice("src/shared.go", reservationOverlap)},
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
