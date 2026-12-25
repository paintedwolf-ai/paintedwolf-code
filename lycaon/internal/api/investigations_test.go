package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func investigationFixture(t *testing.T) (*workerHistoryTestEnv, string, func(string, string) string) {
	t.Helper()
	e, root, exec := databaseFixture(t)
	run := func(sid, sql string) string {
		t.Helper()
		out, err := exec(sid, sql, false)
		testutil.FailErr(t, "actor query", err)
		return out
	}
	return e, root, run
}

// Exercise the real session owner, project registry and worker queue on one
// application store. Each actor writes only through its own broker; a gated
// statement passes the session's destructive write review.
func databaseFixture(t *testing.T) (*workerHistoryTestEnv, string, func(sid, sql string, gated bool) (string, error)) {
	t.Helper()
	ctx := t.Context()
	e := newWorkerHistoryTestEnv(t)
	q := e.queue
	host := e.srv.Admin.SessionAdmin.Lifecycle.Sessions
	host.SetWorkerQueue(e.tasks, q, e.investigations, q.Branches)
	e.databases = t.TempDir()
	folders := scratch.New(e.databases)
	folders.BindNames(e.store.Sessions)
	profiles := []sandbox.ToolProfile{}
	for _, sid := range []string{e.sessionID, e.childID} {
		sess, err := e.store.Sessions.Get(ctx, sid)
		testutil.FailErr(t, "session", err)
		profile, err := host.Profiles.PromptToolProfile(ctx, sess)
		testutil.FailErr(t, "profile", err)
		if len(profiles) == 0 || profiles[0].ID != profile {
			profiles = append(profiles, sandbox.ToolProfile{ID: profile, Tools: map[string]bool{"command": true, "python": true}, ReadGlobs: []string{"{self}/**", "{job}/**"}, CommandEffects: toolcontract.AllCommandEffects()})
		}
	}
	boundary := sandbox.NewBoundary(sandbox.Config{}, profiles)
	policy := toolprofiles.NewProfilePolicyEngine(boundary)
	testutil.FailErr(t, "bind databases", host.Workspace.BindDatabases(ctx, folders, boundary))
	t.Cleanup(func() { testutil.FailErr(t, "close database views", host.Workspace.CloseDatabases()) })
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "limits", err)
	memory, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "memory", err)
	var root string
	exec := func(sid, sql string, gated bool) (string, error) {
		t.Helper()
		sess, err := e.store.Sessions.Get(ctx, sid)
		testutil.FailErr(t, "session", err)
		profile, err := host.Profiles.PromptToolProfile(ctx, sess)
		testutil.FailErr(t, "profile", err)
		frozen, _, err := policy.FreezeCommandProfile(sandbox.WithSessionID(ctx, sid), profile)
		testutil.FailErr(t, "freeze actor profile", err)
		f, err := host.Workspace.DatabaseFrame(frozen, sess, profile)
		testutil.FailErr(t, "database frame", err)
		if f == nil || len(f.Entries()) != 1 {
			t.Fatal("missing actor frame", profile)
		}
		entry := f.Entries()[0]
		other := e.childID
		if sid == other {
			other = e.sessionID
		}
		foreign, _, err := policy.FreezeCommandProfile(sandbox.WithSessionID(ctx, other), profile)
		testutil.FailErr(t, "freeze foreign session", err)
		delivered := false
		err = f.Guard(foreign, []string{entry.Key}, func() error { delivered = true; return nil })
		if delivered || !errors.Is(err, workspace.ErrStale) {
			t.Fatalf("foreign session delivery=%v guard error=%v", delivered, err)
		}
		root = entry.RootID()
		in, err := f.ReviewOperand(entry, projectpaths.DatabaseBudget{Memory: memory}, true)
		testutil.FailErr(t, "operand", err)
		var out bytes.Buffer
		in.Stdout = &out
		in.Args = append(in.Args, sql)
		in.OperationID = uuid.NewString()
		in.AdmitWrite = func(context.Context, shell.Write) error { return nil }
		if gated {
			in.AdmitWrite = f.WriteGate(entry, nil, nil).Admit
		}
		_, err = shell.Run(frozen, in)
		return out.String(), err
	}
	_, err = exec(e.sessionID, "BEGIN;CREATE TABLE tasks(i);INSERT INTO tasks VALUES(42);COMMIT", false)
	testutil.FailErr(t, "seed database", err)
	return e, root, exec
}

func activeInvestigation(t *testing.T) (*workerHistoryTestEnv, string, func(string, string) string, string) {
	t.Helper()
	ctx := t.Context()
	e, root, run := investigationFixture(t)
	q := e.queue
	id, err := q.EnqueueWithProjectID(ctx, e.projectID, wire.WorkerTask{ParentSessionID: e.sessionID, AgentType: "implementer", Brief: "review", Prompt: "review", ExecutionTarget: wire.ExecutionTargetLocal})
	testutil.FailErr(t, "enqueue", err)
	_, err = q.ClaimNext(ctx, worker.ClaimRequest{ClaimedBy: "runner", ExecutionTarget: wire.ExecutionTargetLocal})
	testutil.FailErr(t, "claim", err)
	testutil.FailErr(t, "bind worker", q.SetChildSessionID(ctx, id, e.childID))
	return e, root, run, id
}
func TestInvestigationRoutePagination(t *testing.T) {
	e, root, run, _ := activeInvestigation(t)
	run(e.sessionID, "CREATE TABLE alpha(i); CREATE TABLE zeta(i)")
	read := func(root, cursor, limit string, status int) wire.InvestigationOptions {
		t.Helper()
		query := url.Values{"root_id": {root}, "limit": {limit}}
		if cursor != "" {
			query.Set("cursor", cursor)
		}
		w := httptest.NewRecorder()
		e.srv.ServeHTTP(w, newAuthedRequest(http.MethodGet, "/v1/sessions/"+e.sessionID+"/investigations?"+query.Encode(), nil))
		var data wire.InvestigationOptions
		if w.Code != status {
			t.Fatalf("read page expected %d, got %d %s", status, w.Code, w.Body.String())
		}
		if status == http.StatusOK {
			testutil.FailErr(t, "decode page", json.Unmarshal(w.Body.Bytes(), &data))
		} else if bytes.Contains(w.Body.Bytes(), []byte("offers")) {
			t.Fatalf("invalid page %d %s", w.Code, w.Body.String())
		}
		return data
	}
	first := read(root, "", "1", http.StatusOK)
	if len(first.Offers) != 1 || first.Offers[0].Table != "alpha" || first.NextCursor == "" {
		t.Fatal(first)
	}
	second := read(root, first.NextCursor, "2", http.StatusOK)
	if len(second.Offers) != 2 || second.Offers[0].Table != "tasks" || second.Offers[1].Table != "zeta" || second.NextCursor != "" {
		t.Fatal(second)
	}
	read(root, "", "0", http.StatusBadRequest)
	read(root, "", "257", http.StatusBadRequest)
	read(root, "!"+first.NextCursor, "1", http.StatusBadRequest)
	read(uuid.NewString(), first.NextCursor, "1", http.StatusBadRequest)
	run(e.sessionID, "INSERT INTO tasks VALUES (7)")
	read(root, first.NextCursor, "1", http.StatusConflict)
}
func TestInvestigationRoute(t *testing.T) {
	ctx := t.Context()
	e, root, run, id := activeInvestigation(t)
	task, ok, err := e.tasks.ReadTask(ctx, id)
	if !ok || err != nil {
		t.Fatal("read task", err)
	}
	send := func(sid string, post *wire.InvestigationTransfer, expect bool) []byte {
		t.Helper()
		path := "/v1/sessions/" + sid + "/investigations"
		method := http.MethodGet
		var body io.Reader
		if post == nil {
			path += "?root_id=" + url.QueryEscape(root)
		} else {
			method = http.MethodPost
			data, err := json.Marshal(post)
			testutil.FailErr(t, "encode", err)
			body = bytes.NewReader(data)
		}
		w := httptest.NewRecorder()
		e.srv.ServeHTTP(w, newAuthedRequest(method, path, body))
		if (w.Code == 200) != expect || w.Code >= 500 {
			t.Fatalf("%s %d %s", method, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	review := func(adopt bool, name string) wire.InvestigationTransfer {
		t.Helper()
		var opts wire.InvestigationOptions
		testutil.FailErr(t, "list", json.Unmarshal(send(e.sessionID, nil, true), &opts))
		if len(opts.Offers) != 1 {
			t.Fatalf("offers %+v", opts)
		}
		item := opts.Offers[0]
		if item.Adopt != adopt || item.Table != "tasks" {
			t.Fatalf("wrong offer %+v", item)
		}
		return wire.InvestigationTransfer{Action: "copy", Owner: item.Owner, RootID: root, OperationID: uuid.NewString(), Digest: item.Digest, Adopt: adopt, Destination: name}
	}
	fork := review(false, "tasks")
	send(e.childID, &fork, false)
	wrong := fork
	wrong.Owner = string(bytes.Repeat([]byte("0"), 64))
	send(e.sessionID, &wrong, false)
	for _, action := range []string{"", "invalid", "check"} {
		attempt := fork
		// A check closes its operation, so the transfer below has its own.
		attempt.Action, attempt.OperationID = action, uuid.NewString()
		send(e.sessionID, &attempt, false)
	}
	if next := review(false, "tasks"); next.Digest != fork.Digest {
		t.Fatal("receipt lookup performed transfer")
	}
	receipt := send(e.sessionID, &fork, true)
	fork.Action = "check"
	if !bytes.Equal(receipt, send(e.sessionID, &fork, true)) {
		t.Fatal("reply loss fork")
	}
	run(e.childID, "UPDATE tasks SET i=99")
	if run(e.sessionID, "SELECT i FROM tasks") != "42\n" {
		t.Fatal("worker modified parent")
	}
	if ok, err := e.queue.Complete(ctx, task, wire.WorkerResult{Status: "complete"}); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if !bytes.Equal(receipt, send(e.sessionID, &fork, true)) {
		t.Fatal("receipt after completion")
	}
	// Only the original receipt remains available. A new copy cannot use
	// the pre-settlement direction, even with the current job and attempt.
	expired := fork
	expired.OperationID, expired.Action, expired.Destination = uuid.NewString(), "copy", "replacement"
	send(e.sessionID, &expired, false)
	adopt := review(true, "accepted")
	reversed := adopt
	reversed.Adopt = false
	send(e.sessionID, &reversed, false)
	receipt = send(e.sessionID, &adopt, true)
	adopt.Action = "check"
	if !bytes.Equal(receipt, send(e.sessionID, &adopt, true)) {
		t.Fatal("reply loss adoption")
	}
	if run(e.sessionID, "SELECT tasks.i,accepted.i FROM tasks,accepted") != "42|99\n" {
		t.Fatal("changed fork not isolated")
	}
	adopt.Destination = "another"
	send(e.sessionID, &adopt, false)
	_, err = e.store.Sessions.SetMode(ctx, e.sessionID, wire.SessionModeAsk)
	testutil.FailErr(t, "revoke", err)
	send(e.sessionID, &fork, false)
}

// A worker that goes on keeps the investigation of each finished round
// adoptable by that round's own result, until the result is rejected.
func TestFinishedRoundStaysAdoptableWhileItsWorkerGoesOn(t *testing.T) {
	ctx := t.Context()
	e, root, run := investigationFixture(t)
	coord := workerrecords.Actor{SessionID: e.sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: e.sessionID}
	created, err := e.records.CreateWorker(ctx, coord, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{Name: "scout", AgentType: "implementer", ScopeMode: "write", ChildSessionID: e.childID})
	testutil.FailErr(t, "create worker", err)
	start := func(op string) wire.WorkerTask {
		t.Helper()
		id, err := e.queue.EnqueueWithProjectID(ctx, e.projectID, wire.WorkerTask{ParentSessionID: e.sessionID, ChildSessionID: e.childID, AgentType: "implementer", Brief: "review", Prompt: "review", ExecutionTarget: wire.ExecutionTargetLocal})
		testutil.FailErr(t, "enqueue", err)
		_, err = e.records.AdmitRound(ctx, coord, workerrecords.Op{ID: op}, created.WorkerID, workerrecords.RoundSpec{JobID: id, ExecutionTarget: "local"})
		testutil.FailErr(t, "admit round", err)
		_, err = e.queue.ClaimNext(ctx, worker.ClaimRequest{ClaimedBy: "runner", ExecutionTarget: wire.ExecutionTargetLocal})
		testutil.FailErr(t, "claim", err)
		task, ok, err := e.tasks.ReadTask(ctx, id)
		if err != nil || !ok {
			t.Fatalf("read round: found=%t err=%v", ok, err)
		}
		return *task
	}
	finish := func(task wire.WorkerTask) {
		t.Helper()
		if ok, err := e.queue.Complete(ctx, &task, wire.WorkerResult{Status: "complete"}); !ok || err != nil {
			t.Fatal("complete", ok, err)
		}
	}
	offers := func() map[int]wire.InvestigationOffer {
		t.Helper()
		w := httptest.NewRecorder()
		e.srv.ServeHTTP(w, newAuthedRequest(http.MethodGet, "/v1/sessions/"+e.sessionID+"/investigations?root_id="+url.QueryEscape(root), nil))
		var opts wire.InvestigationOptions
		testutil.FailErr(t, "decode offers", json.Unmarshal(w.Body.Bytes(), &opts))
		out := map[int]wire.InvestigationOffer{}
		for _, offer := range opts.Offers {
			if offer.Adopt {
				if offer.Table != "notes" || out[offer.Round].Owner != "" {
					t.Fatalf("offers %+v", opts.Offers)
				}
				out[offer.Round] = offer
			}
		}
		return out
	}
	adopt := func(offer wire.InvestigationOffer, name string, want bool) {
		t.Helper()
		body, err := json.Marshal(wire.InvestigationTransfer{Action: "copy", Owner: offer.Owner, RootID: root, OperationID: uuid.NewString(), Digest: offer.Digest, Adopt: true, Destination: name})
		testutil.FailErr(t, "encode", err)
		w := httptest.NewRecorder()
		e.srv.ServeHTTP(w, newAuthedRequest(http.MethodPost, "/v1/sessions/"+e.sessionID+"/investigations", bytes.NewReader(body)))
		if (w.Code == http.StatusOK) != want {
			t.Fatalf("adopt round %d as %s: %d %s", offer.Round, name, w.Code, w.Body.String())
		}
	}

	first := start("round-1")
	run(e.childID, "CREATE TABLE notes AS SELECT 'first' AS note")
	finish(first)
	second := start("round-2")
	during := offers()
	if len(during) != 1 || during[1].Table == "" {
		t.Fatalf("a running next round withdrew the finished one: %+v", during)
	}
	adopt(during[1], "from_first", true)
	// The next round has a database of its own, so its result cannot hold the
	// first one's tables.
	run(e.childID, "CREATE TABLE notes AS SELECT 'second' AS note")
	finish(second)
	settled := offers()
	if len(settled) != 2 {
		t.Fatalf("settled rounds %+v", settled)
	}
	adopt(settled[2], "from_second", true)
	if got := run(e.sessionID, "SELECT a.note,b.note FROM from_first a,from_second b"); got != "first|second\n" {
		t.Fatalf("adopted notes %q", got)
	}
	before := offers()
	task, ok, err := e.tasks.ReadTask(ctx, first.ID)
	if err != nil || !ok || task.ResultHandle == "" {
		t.Fatalf("first result: found=%t err=%v", ok, err)
	}
	_, err = e.records.SetChange(ctx, coord, workerrecords.Op{ID: "reject"}, task.ResultHandle, workerrecords.Change{State: workerrecords.ChangeRejected})
	testutil.FailErr(t, "reject", err)
	adopt(before[1], "rejected", false)
	if left := offers(); len(left) != 1 || left[2].Digest != before[2].Digest {
		t.Fatalf("offers after a rejection %+v", left)
	}
}

func TestDatabaseWorkerAssignmentProjectionAndTurnover(t *testing.T) {
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "1")
	ctx := t.Context()
	e, _, _, id := activeInvestigation(t)
	host := e.srv.Admin.SessionAdmin.Lifecycle.Sessions
	sess, err := e.store.Sessions.Get(ctx, e.childID)
	testutil.FailErr(t, "session", err)
	profile, err := host.Profiles.PromptToolProfile(ctx, sess)
	testutil.FailErr(t, "worker profile", err)
	active := workercontext.WithJob(ctx, id)
	frame, err := host.Workspace.DatabaseFrame(active, sess, profile)
	testutil.FailErr(t, "database frame", err)
	if frame == nil || len(frame.Entries()) != 1 {
		t.Fatal("missing worker frame")
	}
	keys := []string{frame.Entries()[0].Key}
	current := sandbox.WithActorScope(active, sess.ID, profile, id)
	testutil.FailErr(t, "current delivery", frame.Guard(current, keys, func() error { return nil }))
	denied := func(ctx context.Context) {
		t.Helper()
		published := false
		err := frame.Guard(ctx, keys, func() error { published = true; return nil })
		if published || !errors.Is(err, workspace.ErrStale) {
			t.Fatalf("stale delivery=%v err=%v", published, err)
		}
	}
	denied(sandbox.WithActorScope(active, sess.ID, profile, "old-job"))
	denied(sandbox.WithActorScope(active, sess.ID, "other", id))
	refs, err := host.Workspace.Roots(ctx, sess)
	testutil.FailErr(t, "roots", err)
	ambient := sandbox.WithActorScope(ctx, e.sessionID, "parent", "old-job")
	rows, _ := prompts.WorkspaceRootRows(refs, sess.WorkspaceRootID)
	rows = host.Workspace.ProjectDatabases(ambient, sess.ID, profile, rows)
	kick := prompts.RootsChangedKickData(projectroot.DiffRoots(nil, refs), refs, sess.WorkspaceRootID)
	host.Workspace.RefreshDatabaseRows(ambient, sess.ID, profile, kick)
	for _, projection := range [][]map[string]any{rows, kick["after"].([]map[string]any)} {
		if len(projection) != 1 {
			t.Fatalf("worker rows %+v", projection)
		}
		candidate, ok := projection[0]["database_candidate"].(prompts.DatabaseCandidate)
		if !ok || candidate.Profile != profile || candidate.RootGeneration != frame.Epoch() {
			t.Fatalf("worker projection %+v", projection)
		}
	}
	task, found, err := e.tasks.ReadTask(ctx, id)
	if err != nil || !found {
		t.Fatal("worker", err)
	}
	if ok, err := e.queue.Complete(ctx, task, wire.WorkerResult{Status: "complete"}); err != nil || !ok {
		t.Fatal("complete", err)
	}
	// Settlement retires the active writer. Only the reviewed source remains.
	denied(ctx)
	if f, _ := host.Workspace.DatabaseFrame(ctx, sess, profile); f != nil {
		t.Fatal("settled job retained command authority")
	}
	settled, found, err := e.tasks.ReadTask(ctx, id)
	if err != nil || !found {
		t.Fatalf("read settled task: found=%t err=%v", found, err)
	}
	review, err := host.Workspace.InvestigationFrame(ctx, sess, profile, settled)
	testutil.FailErr(t, "open settled review", err)
	if review == nil || len(review.Entries()) != 1 || review.Entries()[0].Key != keys[0] {
		t.Fatal("settled worker lost its source for review")
	}
	testutil.FailErr(t, "completed review", review.Guard(ctx, keys, func() error { return nil }))
	entry := review.Entries()[0]
	if _, _, ro := review.Operand(entry.RootID(), entry.Label); !ro {
		t.Fatal("completed worker exposed as writable")
	}
	next, err := e.queue.EnqueueWithProjectID(ctx, e.projectID, wire.WorkerTask{ParentSessionID: e.sessionID, ChildSessionID: e.childID, AgentType: "implementer", Brief: "next", Prompt: "next", ExecutionTarget: wire.ExecutionTargetLocal, CreatedAt: task.CreatedAt.AddDate(0, 0, 1)})
	testutil.FailErr(t, "replacement", err)
	denied(ctx)
	host.Workspace.RefreshDatabaseRows(active, sess.ID, profile, kick)
	if _, ok := kick["after"].([]map[string]any)[0]["database_candidate"]; ok {
		t.Fatal("stale worker kick retained a binding")
	}
	_, err = e.queue.ClaimNext(ctx, worker.ClaimRequest{ClaimedBy: "runner", ExecutionTarget: wire.ExecutionTargetLocal})
	testutil.FailErr(t, "claim replacement", err)
	denied(ctx)
	if f, _ := host.Workspace.DatabaseFrame(active, sess, profile); f != nil {
		t.Fatal("old job acquired replacement frame")
	}
	renewed, err := host.Workspace.DatabaseFrame(workercontext.WithJob(ctx, next), sess, profile)
	testutil.FailErr(t, "database frame", err)
	if renewed == nil || len(renewed.Entries()) != 1 || renewed.Entries()[0].Key == keys[0] {
		t.Fatal("replacement reused old authority")
	}
}

type changedDatabaseAttempt struct{ *worker.TaskReads }

func (q changedDatabaseAttempt) DatabaseAssignment(ctx context.Context, project, parent, child, settled string) (string, int64, wire.WorkerStatus, error) {
	id, attempt, status, err := q.TaskReads.DatabaseAssignment(ctx, project, parent, child, settled)
	return id, attempt + 1, status, err
}

type unreadDatabaseAttempt struct{ err error }

func (q unreadDatabaseAttempt) DatabaseAssignment(context.Context, string, string, string, string) (string, int64, wire.WorkerStatus, error) {
	return "", 0, "", q.err
}

// A worker whose assignment was not read still has its investigation. The tool
// context, which command and Python answer from, an operand and the list report
// the failure instead of answering that there is none.
func TestUnreadDatabaseAssignmentIsNotAnAbsentDatabase(t *testing.T) {
	e, root, _, id := activeInvestigation(t)
	ctx := workercontext.WithJob(t.Context(), id)
	host := e.srv.Admin.SessionAdmin.Lifecycle.Sessions
	sess, err := e.store.Sessions.Get(ctx, e.childID)
	testutil.FailErr(t, "child", err)
	profile, err := host.Profiles.PromptToolProfile(ctx, sess)
	testutil.FailErr(t, "worker profile", err)
	unread := unreadDatabaseAttempt{errors.New("worker store busy")}
	host.Workspace.BindDatabaseWorkers(unread)

	tc, err := host.ToolContext.Build(ctx, sess, profile, inject.Machine{ProfileID: profile})
	testutil.FailErr(t, "unread databases blocked the other tools", err)
	if tc.Host.Databases != nil || !errors.Is(tc.Host.DatabaseFault, unread.err) {
		t.Fatalf("tool context frame=%v err=%v", tc.Host.Databases, tc.Host.DatabaseFault)
	}
	folder := tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: t.TempDir(), IsPrimary: true}}}
	paths, err := projectpaths.NewProgramPaths(ctx, nil, tools.ToolContext{Source: folder, Host: tc.Host}, "")
	testutil.FailErr(t, "program paths", err)
	if _, _, err := projectpaths.DatabaseOperand(paths, "$db/root.db"); !errors.Is(err, unread.err) {
		t.Fatalf("operand of unread databases: %v", err)
	}

	w := httptest.NewRecorder()
	e.srv.ServeHTTP(w, newAuthedRequest(http.MethodGet, "/v1/sessions/"+e.sessionID+"/investigations?"+url.Values{"root_id": {root}}.Encode(), nil))
	var listed wire.InvestigationOptions
	testutil.FailErr(t, "decode list", json.Unmarshal(w.Body.Bytes(), &listed))
	if w.Code != http.StatusOK || len(listed.Offers) != 0 || len(listed.Coverage.Gaps) != 1 || listed.Coverage.Gaps[0].Reason != wire.DatabaseGapUnavailable {
		t.Fatalf("unread investigations listed: %d %s", w.Code, w.Body.String())
	}
}

func TestDatabaseWorkerRechecksParentAndAttemptBeforePublication(t *testing.T) {
	e, _, _, id := activeInvestigation(t)
	ctx := workercontext.WithJob(t.Context(), id)
	host := e.srv.Admin.SessionAdmin.Lifecycle.Sessions
	sess, err := e.store.Sessions.Get(ctx, e.childID)
	testutil.FailErr(t, "child", err)
	profile, err := host.Profiles.PromptToolProfile(ctx, sess)
	testutil.FailErr(t, "worker profile", err)
	parent, err := e.store.Sessions.Get(ctx, e.sessionID)
	testutil.FailErr(t, "parent", err)
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "limits", err)
	memory, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "memory", err)
	capture := func(write bool) *workspace.Frame {
		t.Helper()
		current, err := e.store.Sessions.Get(ctx, sess.ID)
		testutil.FailErr(t, "refresh child", err)
		f, err := host.Workspace.DatabaseFrame(ctx, current, profile)
		testutil.FailErr(t, "worker frame", err)
		if f == nil || len(f.Entries()) != 1 {
			t.Fatal("missing worker assignment")
		}
		entry := f.Entries()[0]
		_, _, ro := f.Operand(entry.RootID(), entry.Label)
		_, err = f.ReviewOperand(entry, projectpaths.DatabaseBudget{Memory: memory}, true)
		if ro == write || (err == nil) != write {
			t.Fatalf("want write %v, read-only=%v, admission=%v", write, ro, err)
		}
		return f
	}
	deny := func(f *workspace.Frame) {
		t.Helper()
		copies := 0
		err := f.Guard(ctx, []string{f.Entries()[0].Key}, func() error { copies++; return nil })
		if !errors.Is(err, workspace.ErrStale) || copies != 0 {
			t.Fatalf("expired worker frame copied %d, err=%v", copies, err)
		}
	}
	first := capture(true)
	_, err = e.store.Sessions.SetMode(ctx, parent.ID, wire.SessionModeAsk)
	testutil.FailErr(t, "parent ask", err)
	if f, _ := host.Workspace.DatabaseFrame(ctx, sess, profile); f != nil {
		t.Fatal("stale root mode accepted for admission")
	}
	deny(first)
	reader := capture(false)
	_, err = e.store.Sessions.SetMode(ctx, parent.ID, parent.Mode)
	testutil.FailErr(t, "parent restore", err)
	deny(reader)
	before := capture(true)
	host.Workspace.BindDatabaseWorkers(changedDatabaseAttempt{e.tasks})
	deny(before)
	after := capture(true)
	if after.Entries()[0].Key == before.Entries()[0].Key {
		t.Fatal("same-job retry inherited previous attempt")
	}
}

func TestDatabaseActorMatchesDefaultInvocationProfile(t *testing.T) {
	for _, agent := range []string{"", "implement", "coordinator", "custom"} {
		tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "worker", Agent: agent, WorkerJobID: "job"}}
		ctx := tools.SandboxScopeContext(sandbox.WithActorScope(t.Context(), "old", "other", "stale"), tc)
		if sandbox.SessionIDFromContext(ctx) != "worker" || sandbox.ScopeTokensFromContext(ctx) != (sandbox.ScopeTokens{Self: tc.ProfileID(), Job: "job"}) {
			t.Fatalf("scope failed to use resolved actor for %q", agent)
		}
	}
}
