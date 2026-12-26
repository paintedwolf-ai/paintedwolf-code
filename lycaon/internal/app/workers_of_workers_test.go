package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/coordinator/turnreadertest"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workermessaging"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/pkg/api"
)

type nestedNode struct {
	name      string
	sessionID string
	parentID  string
	workerID  string
	jobID     string
	ckptID    string
	path      string
	coord     workerrecords.Actor
	actor     workerrecords.Actor
}

type nestedWorkerTree struct {
	sqlDB     *db.Store
	recStore  *workerrecords.Store
	nodes     []*nestedNode
	byName    map[string]*nestedNode
	manifests map[string]checkpoint.Manifest
}

func seedNestedWorkerTree(t *testing.T) *nestedWorkerTree {
	t.Helper()
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "workers-of-workers.db")
	now := timelayout.Format(time.Now().UTC())
	testdbseed.InsertSession(t, sqlDB, "sess-root", testdbseed.DefaultProjectID)
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-vis", t.TempDir())

	recStore := workerrecords.New(sqlDB)
	nodes := []*nestedNode{
		{name: "w1", sessionID: "sess-w1", parentID: "sess-root", jobID: "job-w1", ckptID: "ckpt-w1", path: "w1/file.go"},
		{name: "w2", sessionID: "sess-w2", parentID: "sess-root", jobID: "job-w2", ckptID: "ckpt-w2", path: "w2/file.go"},
		{name: "v1", sessionID: "sess-v1", parentID: "sess-w1", jobID: "job-v1", ckptID: "ckpt-v1", path: "v1/file.go"},
		{name: "v2", sessionID: "sess-v2", parentID: "sess-w2", jobID: "job-v2", ckptID: "ckpt-v2", path: "v2/file.go"},
	}
	byName := map[string]*nestedNode{}
	manifests := map[string]checkpoint.Manifest{}
	for _, n := range nodes {
		testdbseed.InsertChildSession(t, sqlDB, n.sessionID, n.parentID)
		n.coord = workerrecords.Actor{SessionID: n.parentID, Role: workerrecords.RoleCoordinator, PrincipalID: n.parentID}
		n.actor = workerrecords.Actor{SessionID: n.sessionID, Role: workerrecords.RoleWorker, PrincipalID: n.sessionID}
		created, err := recStore.CreateWorker(ctx, n.coord, workerrecords.Op{ID: "create-" + n.name}, workerrecords.WorkerSpec{
			Name: n.name, AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: n.sessionID,
			Charter: api.WorkerTaskCharter{Goal: "goal for " + n.name},
		})
		testutil.FailErr(t, "create "+n.name, err)
		n.workerID = created.WorkerID
		filesJSON, err := json.Marshal([]string{n.path})
		testutil.FailErr(t, "marshal files "+n.name, err)
		resultJSON, err := json.Marshal(api.WorkerResult{
			Status:           "complete",
			CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete", Brief: "report from " + n.name},
		})
		testutil.FailErr(t, "marshal result "+n.name, err)
		_, err = sqlDB.ExecContext(ctx, `INSERT INTO worker_jobs (
			id, project_id, parent_session_id, child_session_id, workspace_root_id,
			agent_type, status, prompt, brief, overlay_id, files_json, result_json, created_at
		) VALUES (?, ?, ?, ?, 'root-vis', 'implementer', 'running', 'p', 'b', ?, ?, ?, ?)`,
			n.jobID, testdbseed.DefaultProjectID, n.parentID, n.sessionID, "res-"+n.name, string(filesJSON), string(resultJSON), now)
		testutil.FailErr(t, "insert job "+n.jobID, err)
		admitRunningRound(t, recStore, n.coord, n.workerID, n.jobID)
		endRunningRound(t, sqlDB, n.jobID, n.ckptID, now)
		_, err = sqlDB.ExecContext(ctx, `INSERT INTO worker_results (
			id, worker_job_id, status, created_at
		) VALUES (?, ?, 'complete', ?)`, "res-"+n.name, n.jobID, now)
		testutil.FailErr(t, "insert result "+n.name, err)
		liveJobID := n.jobID + "-live"
		_, err = sqlDB.ExecContext(ctx, `INSERT INTO worker_jobs (
			id, project_id, parent_session_id, child_session_id, workspace_root_id,
			agent_type, status, prompt, brief, created_at
		) VALUES (?, ?, ?, ?, 'root-vis', 'implementer', 'running', 'p', 'b', ?)`,
			liveJobID, testdbseed.DefaultProjectID, n.parentID, n.sessionID, now)
		testutil.FailErr(t, "insert live job "+liveJobID, err)
		admitRunningRound(t, recStore, n.coord, n.workerID, liveJobID)
		manifests[n.ckptID] = checkpoint.Manifest{
			CheckpointID: n.ckptID,
			Entries: []checkpoint.ManifestEntry{
				{
					Path: layeredfs.QualifiedPath{RootID: "root-vis", Rel: n.path},
					Kind: layeredfs.EntryRegular,
					Base: layeredfs.BaseCapture{Kind: layeredfs.EntryRegular},
				},
			},
		}
		byName[n.name] = n
	}
	return &nestedWorkerTree{sqlDB: sqlDB, recStore: recStore, nodes: nodes, byName: byName, manifests: manifests}
}

func TestWorkersOfWorkersChatRecordsAndBranchIsolation(t *testing.T) {
	ctx := t.Context()
	tree := seedNestedWorkerTree(t)
	assertNestedChatDelivery(t, tree)
	assertNestedCoordinationRecords(t, tree)

	// Verify waitWorkerKnown follows the parent->child relation across depths and branches.
	known := waitWorkerKnown(tree.recStore, stubWaitJobs{})
	if !known(ctx, "sess-root", "w1") || !known(ctx, "sess-root", "w2") || known(ctx, "sess-root", "v1") || known(ctx, "sess-root", "v2") {
		t.Fatalf("root waitWorkerKnown violated parent->child scope")
	}
	if !known(ctx, "sess-w1", "v1") || known(ctx, "sess-w1", "v2") || known(ctx, "sess-w1", "w2") {
		t.Fatalf("w1 waitWorkerKnown violated parent->child scope")
	}
	if !known(ctx, "sess-w2", "v2") || known(ctx, "sess-w2", "v1") || known(ctx, "sess-w2", "w1") {
		t.Fatalf("w2 waitWorkerKnown violated parent->child scope")
	}
	if known(ctx, "sess-v1", "w1") || known(ctx, "sess-v1", "v2") {
		t.Fatalf("v1 waitWorkerKnown should know no child workers")
	}
}

func assertNestedChatDelivery(t *testing.T, tree *nestedWorkerTree) {
	t.Helper()
	ctx := t.Context()
	recStore, byName := tree.recStore, tree.byName

	// Send instructions down and reports up across both branches and depths.
	type expectedDelivery struct {
		body      string
		recipient string
	}
	var allMessages []expectedDelivery
	sendMsg := func(from workerrecords.Actor, n *nestedNode, op, body string, needsReply bool, recipient string) {
		t.Helper()
		_, err := recStore.AppendMessage(ctx, from, workerrecords.Op{ID: op}, n.workerID, workerrecords.MessageSpec{
			Body: body, NeedsReply: needsReply,
		})
		testutil.FailErr(t, "append "+op, err)
		allMessages = append(allMessages, expectedDelivery{body: body, recipient: recipient})
	}
	sendMsg(byName["w1"].coord, byName["w1"], "m-root-w1", "instruction for w1", false, "sess-w1")
	sendMsg(byName["w2"].coord, byName["w2"], "m-root-w2", "instruction for w2", false, "sess-w2")
	sendMsg(byName["w1"].actor, byName["w1"], "m-w1-root", "report from w1", false, "sess-root")
	sendMsg(byName["v1"].coord, byName["v1"], "m-w1-v1", "instruction for v1", false, "sess-v1")
	sendMsg(byName["v1"].actor, byName["v1"], "m-v1-w1", "question from v1", true, "sess-w1")
	sendMsg(byName["v2"].coord, byName["v2"], "m-w2-v2", "instruction for v2", false, "sess-v2")
	sendMsg(byName["v2"].actor, byName["v2"], "m-v2-w2", "question from v2", true, "sess-w2")

	// Invariant: every unread message has a reader (its exact recipient session)
	// and is never delivered to any other session in the tree.
	delivery := &workermessaging.Delivery{Records: recStore}
	sessions := []*api.Session{
		{ID: "sess-root"},
		{ID: "sess-w1", ParentSessionID: "sess-root"},
		{ID: "sess-w2", ParentSessionID: "sess-root"},
		{ID: "sess-v1", ParentSessionID: "sess-w1"},
		{ID: "sess-v2", ParentSessionID: "sess-w2"},
	}
	deliveredBodies := map[string]map[string]bool{}
	for _, s := range sessions {
		pages, err := delivery.PrepareMessages(ctx, s)
		testutil.FailErr(t, "prepare "+s.ID, err)
		bodies := map[string]bool{}
		for _, p := range pages {
			for _, line := range p.Lines {
				bodies[line.Body] = true
			}
		}
		deliveredBodies[s.ID] = bodies
	}
	for _, msg := range allMessages {
		for _, s := range sessions {
			got := deliveredBodies[s.ID][msg.body]
			want := s.ID == msg.recipient
			if got != want {
				t.Fatalf("message %q delivered to %s = %v, want %v", msg.body, s.ID, got, want)
			}
		}
	}

	// Verify assembled prompt for w1 presents BOTH its parent instruction and v1's report,
	// and CommitTurnContext commits both sides so neither replays.
	moduleRoot := testpath.ModuleRoot()
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: moduleRoot})
	inj := prompts.NewInjectRenderer(pe)
	eng := &assembly.AssemblyEngine{}
	eng.SetDeps(assembly.AssemblyDeps{
		Prompts:    pe,
		Injects:    inj,
		TurnReader: turnreadertest.Fixture{}.TurnReader,
		Limits:     func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
		Deliveries: assembly.Deliveries{Messages: delivery},
	})
	w1Sess := &api.Session{
		ID: "sess-w1", ParentSessionID: "sess-root", ProjectID: testdbseed.DefaultProjectID,
		Posture: api.SessionPostureBuild, AgentType: "implementer", WorkspacePath: t.TempDir(),
	}
	eng.BeginPromptTurn(w1Sess.ID)
	assembled, err := eng.BuildCompletionMessages(ctx, w1Sess, []api.Message{{Role: api.MessageRoleUser, Content: "continue"}}, nil)
	testutil.FailErr(t, "assemble w1 turn", err)
	var sawInstruction, sawChildQuestion bool
	for _, m := range assembled {
		for _, part := range m.ContentParts {
			if part.Source != "worker_messages" {
				continue
			}
			if strings.Contains(part.Content, "instruction for w1") {
				sawInstruction = true
			}
			if strings.Contains(part.Content, "question from v1") {
				sawChildQuestion = true
			}
		}
	}
	if !sawInstruction || !sawChildQuestion {
		t.Fatalf("w1 prompt missing side: instruction=%v childQuestion=%v", sawInstruction, sawChildQuestion)
	}
	testutil.FailErr(t, "commit w1 turn", eng.CommitTurnContext(ctx, w1Sess.ID, "resp-w1", nil))
	afterCommit, err := delivery.PrepareMessages(ctx, w1Sess)
	testutil.FailErr(t, "prepare w1 after commit", err)
	if len(afterCommit) != 0 {
		t.Fatalf("w1 messages replayed after commit: %+v", afterCommit)
	}
}

// assertNestedCoordinationRecords verifies coordination records (workers,
// worker_rounds, worker_reports, worker_paths, overlay_paths) across root,
// middle workers, and leaf workers.
func assertNestedCoordinationRecords(t *testing.T, tree *nestedWorkerTree) {
	t.Helper()
	ctx := t.Context()
	sqlDB, recStore, nodes, byName, manifests := tree.sqlDB, tree.recStore, tree.nodes, tree.byName, tree.manifests
	services := worker.NewSQLServices(sqlDB, 2)
	roster := appWorkerRosterSource{
		projectID: testdbseed.DefaultProjectID,
		tasks:     services.Tasks,
		records:   recStore,
		namedWorkers: func(ctx context.Context, sessionID string) ([]api.BoardWorker, error) {
			var out []api.BoardWorker
			for _, n := range nodes {
				if n.parentID != sessionID {
					continue
				}
				out = append(out, api.BoardWorker{
					WorkerID: n.workerID, Name: n.name, ChildSessionID: n.sessionID,
					State: api.WorkerStateWorking, LatestJobID: n.jobID,
				})
			}
			return out, nil
		},
		allWorkers: func(ctx context.Context, sessionID string) ([]workerroster.WorkerRecord, error) {
			var out []workerroster.WorkerRecord
			for _, n := range nodes {
				if n.parentID != sessionID {
					continue
				}
				out = append(out, workerroster.WorkerRecord{
					Worker: workerrecords.Worker{
						ID: n.workerID, SessionID: n.parentID, Name: n.name, ChildSessionID: n.sessionID,
					},
					Board: api.BoardWorker{
						WorkerID: n.workerID, Name: n.name, ChildSessionID: n.sessionID,
						State: api.WorkerStateWorking, LatestJobID: n.jobID,
					},
				})
			}
			return out, nil
		},
		workerRecord: func(_ context.Context, sessionID, workerID string) (workerroster.WorkerRecord, bool, error) {
			for _, n := range nodes {
				if n.parentID != sessionID || n.workerID != workerID {
					continue
				}
				return workerroster.WorkerRecord{
					Worker: workerrecords.Worker{
						ID: n.workerID, SessionID: n.parentID, Name: n.name, ChildSessionID: n.sessionID,
					},
					Board: api.BoardWorker{
						WorkerID: n.workerID, Name: n.name, ChildSessionID: n.sessionID,
						State: api.WorkerStateWorking, LatestJobID: n.jobID,
					},
				}, true, nil
			}
			return workerroster.WorkerRecord{}, false, nil
		},
	}
	mergePlanFor := func(_ context.Context, sessionID string, _ []api.WorkerTask) (*api.OverlayMergePlan, error) {
		var entries []api.OverlayMergePlanEntry
		for _, n := range nodes {
			if n.parentID != sessionID {
				continue
			}
			entries = append(entries, api.OverlayMergePlanEntry{
				OverlayID:    "res-" + n.name,
				Worker:       n.name,
				ChangedPaths: []string{n.path},
			})
		}
		return &api.OverlayMergePlan{PendingCount: len(entries), Entries: entries}, nil
	}
	mergePlanForWorker := func(ctx context.Context, sessionID, _ string, tasks []api.WorkerTask) (*api.OverlayMergePlan, error) {
		return mergePlanFor(ctx, sessionID, tasks)
	}
	checkRecords := func(label, sessionID, parentID, workerID string, isWorker bool, wantNames []string) {
		t.Helper()
		want := map[string]bool{}
		wantJobs := map[string]bool{}
		for _, name := range wantNames {
			want[byName[name].workerID] = true
			wantJobs[byName[name].jobID] = true
		}
		overlaySrc := appOverlaySource{
			projectID:          testdbseed.DefaultProjectID,
			isWorker:           isWorker,
			workerID:           workerID,
			childSessionID:     sessionID,
			tasks:              services.Tasks,
			records:            recStore,
			checkpoints:        stubCheckpointLoader{manifests: manifests},
			mergePlan:          mergePlanFor,
			mergePlanForWorker: mergePlanForWorker,
		}
		readers := &recordrelations.Readers{}
		coordinationrecords.Bind(readers, coordinationrecords.Deps{
			SessionID:       sessionID,
			ParentSessionID: parentID,
			RootSessionID:   "sess-root",
			IsWorker:        isWorker,
			WorkerID:        workerID,
			VisibleRoots:    map[string]bool{"root-vis": true},
			Workers:         roster,
			Overlays:        overlaySrc,
		})

		workers, _, err := readers.Workers(ctx, recordrelations.Request{})
		testutil.FailErr(t, label+" workers", err)
		gotWorkers := map[string]bool{}
		for _, row := range workers {
			gotWorkers[row.WorkerId] = true
		}
		if len(gotWorkers) != len(want) {
			t.Fatalf("%s workers = %v, want %v", label, gotWorkers, want)
		}
		for wid := range want {
			if !gotWorkers[wid] {
				t.Fatalf("%s missing worker %s in workers", label, wid)
			}
		}

		rounds, _, err := readers.WorkerRounds(ctx, recordrelations.Request{})
		testutil.FailErr(t, label+" worker_rounds", err)
		for _, row := range rounds {
			if !want[row.WorkerId] {
				t.Fatalf("%s leaked worker %s in worker_rounds", label, row.WorkerId)
			}
		}

		reports, _, err := readers.WorkerReports(ctx, recordrelations.Request{})
		testutil.FailErr(t, label+" worker_reports", err)
		gotReports := map[string]bool{}
		for _, row := range reports {
			gotReports[row.TaskId] = true
		}
		if len(gotReports) != len(wantJobs) {
			t.Fatalf("%s worker_reports = %v, want %v", label, gotReports, wantJobs)
		}
		for jid := range wantJobs {
			if !gotReports[jid] {
				t.Fatalf("%s missing task %s in worker_reports", label, jid)
			}
		}

		paths, _, err := readers.WorkerPaths(ctx, recordrelations.Request{})
		testutil.FailErr(t, label+" worker_paths", err)
		gotPaths := map[string]bool{}
		for _, row := range paths {
			gotPaths[row.TaskId] = true
		}
		if len(gotPaths) != len(wantJobs) {
			t.Fatalf("%s worker_paths = %v, want %v", label, gotPaths, wantJobs)
		}
		for jid := range wantJobs {
			if !gotPaths[jid] {
				t.Fatalf("%s missing task %s in worker_paths", label, jid)
			}
		}

		overlays, _, err := readers.OverlayPaths(ctx, recordrelations.Request{})
		testutil.FailErr(t, label+" overlay_paths", err)
		gotOverlays := map[string]bool{}
		for _, row := range overlays {
			gotOverlays[row.WorkerId] = true
		}
		if len(gotOverlays) != len(want) {
			t.Fatalf("%s overlay_paths = %v, want %v", label, gotOverlays, want)
		}
		for wid := range want {
			if !gotOverlays[wid] {
				t.Fatalf("%s missing worker %s in overlay_paths", label, wid)
			}
		}
	}

	checkRecords("root", "sess-root", "", "", false, []string{"w1", "w2"})
	checkRecords("w1", "sess-w1", "sess-root", byName["w1"].workerID, true, []string{"w1", "v1"})
	checkRecords("w2", "sess-w2", "sess-root", byName["w2"].workerID, true, []string{"w2", "v2"})
	checkRecords("v1", "sess-v1", "sess-w1", byName["v1"].workerID, true, []string{"v1"})
	checkRecords("v2", "sess-v2", "sess-w2", byName["v2"].workerID, true, []string{"v2"})
}

func TestDamagedNeighborJobDoesNotBreakWorkerReportsOrPaths(t *testing.T) {
	tree := seedNestedWorkerTree(t)
	ctx := t.Context()
	sqlDB, recStore, byName := tree.sqlDB, tree.recStore, tree.byName
	services := worker.NewSQLServices(sqlDB, 2)

	// Corrupt neighbor w2's job row in sess-root so FromRow fails to decode it.
	if _, err := sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET started_at = 'not-a-timestamp' WHERE id = ?`, byName["w2"].jobID); err != nil {
		t.Fatalf("corrupt neighbor job: %v", err)
	}

	boardCalls := map[string]int{}
	roster := appWorkerRosterSource{
		projectID: testdbseed.DefaultProjectID,
		tasks:     services.Tasks,
		records:   recStore,
		namedWorkers: func(_ context.Context, sessionID string) ([]api.BoardWorker, error) {
			boardCalls[sessionID]++
			if sessionID == "sess-root" {
				t.Fatalf("unexpected BoardWorkers scan of parent session %s", sessionID)
			}
			var out []api.BoardWorker
			for _, n := range tree.nodes {
				if n.parentID != sessionID {
					continue
				}
				out = append(out, api.BoardWorker{
					WorkerID: n.workerID, Name: n.name, ChildSessionID: n.sessionID,
					State: api.WorkerStateWorking, LatestJobID: n.jobID,
					ReadPaths: []string{"read/" + n.name + ".go"},
				})
			}
			return out, nil
		},
		boardWorker: func(_ context.Context, sessionID, workerID string) (api.BoardWorker, bool, error) {
			for _, n := range tree.nodes {
				if n.parentID == sessionID && n.workerID == workerID {
					return api.BoardWorker{
						WorkerID: n.workerID, Name: n.name, ChildSessionID: n.sessionID,
						State: api.WorkerStateWorking, LatestJobID: n.jobID,
						ReadPaths: []string{"read/" + n.name + ".go"},
					}, true, nil
				}
			}
			return api.BoardWorker{}, false, nil
		},
	}

	readers := &recordrelations.Readers{}
	coordinationrecords.Bind(readers, coordinationrecords.Deps{
		SessionID:       "sess-w1",
		ParentSessionID: "sess-root",
		RootSessionID:   "sess-root",
		IsWorker:        true,
		WorkerID:        byName["w1"].workerID,
		VisibleRoots:    map[string]bool{"root-vis": true},
		Workers:         roster,
	})

	reports, _, err := readers.WorkerReports(ctx, recordrelations.Request{})
	testutil.FailErr(t, "w1 worker_reports with damaged neighbor", err)
	gotReports := map[string]bool{}
	for _, row := range reports {
		gotReports[row.TaskId] = true
	}
	if !gotReports[byName["w1"].jobID] || !gotReports[byName["v1"].jobID] || len(gotReports) != 2 {
		t.Fatalf("w1 worker_reports = %v, want only w1 and v1", gotReports)
	}

	paths, _, err := readers.WorkerPaths(ctx, recordrelations.Request{})
	testutil.FailErr(t, "w1 worker_paths with damaged neighbor", err)
	gotReadPaths := map[string]bool{}
	for _, row := range paths {
		if row.Kind == "read" {
			gotReadPaths[row.TaskId+":"+row.Path] = true
		}
	}
	if !gotReadPaths[byName["w1"].jobID+":read/w1.go"] || !gotReadPaths[byName["v1"].jobID+":read/v1.go"] {
		t.Fatalf("w1 read paths = %v, want w1 and v1 board read paths", gotReadPaths)
	}

	// Corrupt direct child v1's job row; reads within reach must fail.
	if _, err := sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET started_at = 'not-a-timestamp' WHERE id = ?`, byName["v1"].jobID); err != nil {
		t.Fatalf("corrupt child job: %v", err)
	}
	if _, _, err := readers.WorkerReports(ctx, recordrelations.Request{}); err == nil {
		t.Fatal("w1 worker_reports with damaged child succeeded, want error")
	}
	if _, _, err := readers.WorkerPaths(ctx, recordrelations.Request{}); err == nil {
		t.Fatal("w1 worker_paths with damaged child succeeded, want error")
	}
}

// TestWorkerReadableRecordsRelationsIsolateDamagedSiblingAndFailOnDamagedChild
// walks every records relation from the schema that a worker may read:
//   - an unreadable sibling (corrupted job row in parent session) must leave
//     every relation's rows identical to the healthy baseline;
//   - an unreadable direct child must fail every relation that reads that
//     child's job (worker_reports, worker_paths, overlay_paths); records.workers
//     currently treats unreadable jobs as absent via workerops.Reader.job.
func TestWorkerReadableRecordsRelationsIsolateDamagedSiblingAndFailOnDamagedChild(t *testing.T) {
	ctx := t.Context()
	tree := seedNestedWorkerTree(t)
	sqlDB, recStore, byName := tree.sqlDB, tree.recStore, tree.byName
	services := worker.NewSQLServices(sqlDB, 2)
	realRoster := workerroster.Source{
		Reader: workerops.Reader{
			Records: recStore,
			Jobs:    services.Tasks,
		},
	}
	roster := appWorkerRosterSource{
		projectID:    testdbseed.DefaultProjectID,
		tasks:        services.Tasks,
		records:      recStore,
		namedWorkers: realRoster.Board,
		boardWorker:  realRoster.BoardWorker,
		workerRecord: realRoster.Record,
		allWorkers:   realRoster.AllRecords,
	}
	promotion := promotionstate.New()
	promotion.SetLatestResults(realRoster.LatestResults)
	promotion.SetLatestResultForWorker(realRoster.LatestResultForWorker)
	overlaySrc := appOverlaySource{
		projectID:          testdbseed.DefaultProjectID,
		isWorker:           true,
		workerID:           byName["w1"].workerID,
		childSessionID:     "sess-w1",
		mergePlan:          promotion.MergePlan(),
		mergePlanForWorker: promotion.MergePlanForWorker(),
		tasks:              services.Tasks,
		records:            recStore,
		checkpoints:        stubCheckpointLoader{manifests: tree.manifests},
	}
	readers := &recordrelations.Readers{}
	coordinationrecords.Bind(readers, coordinationrecords.Deps{
		SessionID:       "sess-w1",
		ParentSessionID: "sess-root",
		RootSessionID:   "sess-root",
		IsWorker:        true,
		WorkerID:        byName["w1"].workerID,
		VisibleRoots:    map[string]bool{"root-vis": true},
		Workers:         roster,
		Overlays:        overlaySrc,
	})

	var workerReadable []recordrelations.Relation
	baseline := map[recordrelations.Name][][]any{}
	for _, rel := range recordrelations.All() {
		if rel.Database != "records" {
			continue
		}
		if rel.Owner != "workers" && rel.Owner != "worker_merge" {
			continue // Non-worker/non-overlay relations are not bound in this fixture.
		}
		rows, _, err := readers.Read(ctx, rel.Name, recordrelations.Request{})
		if err != nil {
			t.Fatalf("bound worker-readable relation %s failed in baseline: %v", rel.Name, err)
		}
		workerReadable = append(workerReadable, rel)
		baseline[rel.Name] = rows
	}
	for _, must := range []recordrelations.Name{
		recordrelations.Workers,
		recordrelations.WorkerRounds,
		recordrelations.WorkerReports,
		recordrelations.WorkerPaths,
		recordrelations.OverlayPaths,
	} {
		if _, ok := baseline[must]; !ok {
			t.Fatalf("schema relation %s missing from worker-readable baseline", must)
		}
	}

	// (a) Corrupt sibling w2's job row; every worker-readable relation must
	// return the exact same rows as without the damaged sibling.
	var savedW2StartedAt sql.NullString
	if err := sqlDB.QueryRowContext(ctx, `SELECT started_at FROM worker_jobs WHERE id = ?`, byName["w2"].jobID).Scan(&savedW2StartedAt); err != nil {
		t.Fatalf("read sibling w2 started_at: %v", err)
	}
	if _, err := sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET started_at = 'not-a-timestamp' WHERE id = ?`, byName["w2"].jobID); err != nil {
		t.Fatalf("corrupt sibling w2 job: %v", err)
	}
	for _, rel := range workerReadable {
		got, _, err := readers.Read(ctx, rel.Name, recordrelations.Request{})
		if err != nil {
			t.Fatalf("relation %s failed with damaged sibling w2: %v", rel.Name, err)
		}
		if !reflect.DeepEqual(got, baseline[rel.Name]) {
			t.Fatalf("relation %s rows changed with damaged sibling w2:\ngot:  %#v\nwant: %#v", rel.Name, got, baseline[rel.Name])
		}
	}

	// (b) When a worker's own latest result cannot be read, or a coordinator's
	// session latest results cannot be read, overlay_paths must return an error
	// rather than an empty result.
	readErr := errors.New("latest result read failed")
	failingPromo := promotionstate.New()
	failingPromo.SetLatestResults(func(context.Context, string) (map[string]overlayplan.LatestResult, error) {
		return nil, readErr
	})
	failingPromo.SetLatestResultForWorker(func(context.Context, string, string) (map[string]overlayplan.LatestResult, error) {
		return nil, readErr
	})
	workerFailReaders := &recordrelations.Readers{}
	coordinationrecords.Bind(workerFailReaders, coordinationrecords.Deps{
		SessionID:       "sess-w1",
		ParentSessionID: "sess-root",
		RootSessionID:   "sess-root",
		IsWorker:        true,
		WorkerID:        byName["w1"].workerID,
		VisibleRoots:    map[string]bool{"root-vis": true},
		Workers:         roster,
		Overlays: appOverlaySource{
			projectID:          testdbseed.DefaultProjectID,
			isWorker:           true,
			workerID:           byName["w1"].workerID,
			childSessionID:     "sess-w1",
			mergePlan:          failingPromo.MergePlan(),
			mergePlanForWorker: failingPromo.MergePlanForWorker(),
			tasks:              services.Tasks,
			records:            recStore,
			checkpoints:        stubCheckpointLoader{manifests: tree.manifests},
		},
	})
	var unavail *coordinationrecords.OverlayDataUnavailableError
	if _, _, err := workerFailReaders.OverlayPaths(ctx, recordrelations.Request{}); !errors.As(err, &unavail) || !errors.Is(err, readErr) {
		t.Fatalf("worker overlay_paths with unreadable own latest result: err=%v, want OverlayDataUnavailableError(%v)", err, readErr)
	}
	if _, err := sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET started_at = ? WHERE id = ?`, savedW2StartedAt, byName["w2"].jobID); err != nil {
		t.Fatalf("restore sibling w2 job: %v", err)
	}
	coordFailReaders := &recordrelations.Readers{}
	coordinationrecords.Bind(coordFailReaders, coordinationrecords.Deps{
		SessionID:    "sess-root",
		VisibleRoots: map[string]bool{"root-vis": true},
		Workers:      roster,
		Overlays: appOverlaySource{
			projectID:          testdbseed.DefaultProjectID,
			mergePlan:          failingPromo.MergePlan(),
			mergePlanForWorker: failingPromo.MergePlanForWorker(),
			tasks:              services.Tasks,
			records:            recStore,
			checkpoints:        stubCheckpointLoader{manifests: tree.manifests},
		},
	})
	unavail = nil
	if _, _, err := coordFailReaders.OverlayPaths(ctx, recordrelations.Request{}); !errors.As(err, &unavail) || !errors.Is(err, readErr) {
		t.Fatalf("coordinator overlay_paths with unreadable latest results: err=%v, want OverlayDataUnavailableError(%v)", err, readErr)
	}

	// (c) Corrupt direct child v1's job row; every relation that reads v1's
	// job must return an error. (records.workers reads jobs via workerops.Reader.job
	// which currently treats unreadable jobs as absent.)
	if _, err := sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET started_at = 'not-a-timestamp' WHERE id = ?`, byName["v1"].jobID); err != nil {
		t.Fatalf("corrupt child v1 job: %v", err)
	}
	jobReadingRels := map[recordrelations.Name]bool{
		recordrelations.WorkerReports: true,
		recordrelations.WorkerPaths:   true,
		recordrelations.OverlayPaths:  true,
	}
	for _, rel := range workerReadable {
		if !jobReadingRels[rel.Name] {
			continue
		}
		if _, _, err := readers.Read(ctx, rel.Name, recordrelations.Request{}); err == nil {
			t.Fatalf("relation %s succeeded with damaged direct child v1, want error", rel.Name)
		}
	}
}

type stubWaitJobs struct{}

func (stubWaitJobs) Lookup(context.Context, string) (*api.WorkerTask, bool) { return nil, false }
