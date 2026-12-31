package workers

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// A rewind takes back the files of a landing made in a removed turn, also when
// the worker was dispatched before it. The landing stays on record, but every
// reader that asks what is in the project now sees it as undone, and the
// worker's next round starts without those files.
func TestRewindUndoesALandingForEveryReader(t *testing.T) {
	f := newWorkerFlow(t, "rewound-landing")
	on := true
	testutil.FailErr(t, "enable scanners", f.h.Boards.Snapshot.SecurityScanners.PutGlobal(settings.SecurityScannersUserOverlay{Enabled: &on}))
	registry, ok := f.h.Server.Admin.Scan.Cadence.Registry.(*scantest.MockRegistry)
	if !ok {
		t.Fatalf("scan registry = %T", f.h.Server.Admin.Scan.Cadence.Registry)
	}
	registry.Scanner = &scantest.MockScanner{CategoryList: []api.ScanCategory{api.ScanCategorySAST, api.ScanCategorySecurity}}
	f.seed("main.go", "package main\n")
	ask := func(text string) string {
		t.Helper()
		id := uuid.NewString()
		testutil.FailErr(t, "append ask", f.h.Store.Transcript.AppendMessages(f.ctx, f.sess.ID, api.Message{
			ID: id, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: text,
		}))
		turn, err := f.h.Store.Transcript.ReadSourceTurn(f.ctx, f.sess.ID, 0)
		testutil.FailErr(t, "read turn", err)
		f.call.Identity.UserTurn = turn.Number
		return id
	}
	scans := scan.NewSQLStore(f.h.DB).Reads
	gateScan := func() *api.CodeScan {
		t.Helper()
		required, err := scans.LatestRequiredScanForSession(f.ctx, f.sess.ID)
		testutil.FailErr(t, "read the required scan", err)
		if required == nil {
			t.Fatal("no landing asks for a scan")
		}
		return required
	}
	const kept, undone, after = "package main\n\nvar kept = 1\n", "package main\n\nvar undone = 1\n", "package main\n\nvar after = 1\n"

	ask("Write both files")
	f.scripts.Push("implementer", writes("kept.go", kept), delivers("complete", "Wrote kept"))
	f.start("keeper", "implementer", "Write kept.go", "kept.go")
	f.drain()
	f.scripts.Push("implementer", writes("undone.go", undone), delivers("complete", "Wrote undone"))
	f.start("writer", "implementer", "Write undone.go", "undone.go", "after.go")
	f.drain()
	f.run("promote_overlay", map[string]any{"overlay_id": f.result("keeper", 1).ResultID})
	keptScan := gateScan().ID

	anchor := ask("Land the second file")
	r1 := f.result("writer", 1)
	f.run("promote_overlay", map[string]any{"overlay_id": r1.ResultID})
	f.wantPrimary("undone.go", undone)
	if gateScan().ID == keptScan {
		t.Fatal("the second landing asks for no scan of its own")
	}
	lane := f.lane("writer")

	rewinds := f.h.Sessions.Manager.Chats.Rewinds
	preview, err := rewinds.PreviewRewind(f.ctx, f.sess.ID, anchor)
	testutil.FailErr(t, "preview rewind", err)
	if len(preview.Issues) > 0 {
		t.Fatalf("rewind issues: %+v", preview.Issues)
	}
	stream, unsubscribe, err := f.h.Events.Subscribe(f.ctx, events.Subscription{Project: f.sess.ProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "watch the board", err)
	defer unsubscribe()
	_, err = rewinds.RewindToPrompt(f.ctx, uuid.NewString(), f.sess.ID, anchor, preview.PlanDigest)
	testutil.FailErr(t, "rewind the landing", err)
	// A client that only listens must learn that the landing no longer stands.
	f.h.MemoryHub().FlushDebounced()
	for told := false; !told; {
		select {
		case envelope := <-stream:
			if envelope.Topic != api.EventTopicBoard {
				continue
			}
			var board api.BoardEvent
			testutil.FailErr(t, "decode board", json.Unmarshal(envelope.Data, &board))
			told = slices.ContainsFunc(board.Snapshot.Workers, func(w api.BoardWorker) bool {
				return w.Name == "writer" && w.ResultDisposition == api.WorkerResultUndone
			})
		default:
			t.Fatal("the rewind announced no board that shows the landing undone")
		}
	}

	if _, exists := f.primary("undone.go"); exists {
		t.Fatal("the rewind left the landed file in the project")
	}
	f.wantPrimary("kept.go", kept)
	f.wantChange("writer", r1.ResultID, workerrecords.ChangeLanded)
	roster, err := f.h.Boards.Snapshot.NamedWorkers(f.ctx, f.sess.ID)
	testutil.FailErr(t, "read roster", err)
	shown := map[string]api.WorkerResultDisposition{}
	for _, row := range roster {
		shown[row.Name] = row.ResultDisposition
	}
	if shown["keeper"] != api.WorkerResultLanded || shown["writer"] != api.WorkerResultUndone {
		t.Errorf("roster shows %v, want keeper landed and writer undone", shown)
	}
	got, err := workeroutcomes.ParentSessionMergedWriteChangedPaths(f.ctx, f.h.Workers.Tasks, f.sess.ProjectID, f.sess.ID)
	testutil.FailErr(t, "read promoted paths", err)
	if !slices.Equal(got, []string{"kept.go"}) {
		t.Errorf("promoted paths = %q, want kept.go alone", got)
	}
	if got := gateScan().ID; got != keptScan {
		t.Errorf("closeout waits for scan %s, want the standing landing's %s", got, keptScan)
	}

	ask("Write another file")
	write := writes("after.go", after)
	write.Args["command"] = "test ! -e undone.go && " + write.Args["command"].(string)
	f.scripts.Push("implementer", write, delivers("complete", "Wrote after"))
	f.run("instruct_worker", map[string]any{"worker": "writer", "instructions": "Write after.go instead."})
	f.drain()
	if got := f.lane("writer"); got.Generation == lane.Generation {
		t.Errorf("the next round kept lane %+v, which holds the undone file", got)
	}
	f.run("promote_overlay", map[string]any{"overlay_id": f.result("writer", 2).ResultID})
	f.wantPrimary("after.go", after)
	if _, exists := f.primary("undone.go"); exists {
		t.Error("the next landing brought the undone file back")
	}
	if got := strings.Join(gateScan().TargetPaths, " "); strings.Contains(got, "undone.go") || !strings.Contains(got, "kept.go") || !strings.Contains(got, "after.go") {
		t.Errorf("the next landing scans %q, want kept.go and after.go", got)
	}

	_, err = f.h.DB.ExecContext(f.ctx, `UPDATE worker_jobs SET merge_status = 'unknown' WHERE id = ?`, f.result("keeper", 1).JobID)
	testutil.FailErr(t, "damage a landed job", err)
	if got, err := workeroutcomes.ParentSessionMergedWriteChangedPaths(f.ctx, f.h.Workers.Tasks, f.sess.ProjectID, f.sess.ID); !db.IsDamaged(err) {
		t.Errorf("promoted paths beside a damaged job = %q, %v, want them reported as unknown", got, err)
	}
}
