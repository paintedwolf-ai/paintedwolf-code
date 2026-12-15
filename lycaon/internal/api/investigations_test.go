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
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/worker"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Exercise the real session owner, project registry and worker queue on one
// application store. Each actor writes only through its own broker.
func investigationFixture(t *testing.T) (*workerHistoryTestEnv, string, func(string, string) string) {
	t.Helper()
	ctx := t.Context()
	e := newWorkerHistoryTestEnv(t)
	q := e.queue
	host := e.srv.Admin.SessionAdmin.Lifecycle.Sessions
	host.SetWorkerQueue(q, q.Branches)
	folders := scratch.New(t.TempDir())
	folders.BindNames(e.store.Sessions)
	profiles := []sandbox.ToolProfile{}
	for _, sid := range []string{e.sessionID, e.childID} {
		profile, err := host.Profiles.ResolvePromptToolProfile(ctx, sid)
		testutil.FailErr(t, "profile", err)
		if len(profiles) == 0 || profiles[0].ID != profile {
			profiles = append(profiles, sandbox.ToolProfile{ID: profile, Tools: map[string]bool{"command": true}, CommandEffects: toolcontract.AllCommandEffects()})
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
	run := func(sid, sql string) string {
		t.Helper()
		sess, err := e.store.Sessions.Get(ctx, sid)
		testutil.FailErr(t, "session", err)
		profile, err := host.Profiles.PromptToolProfile(ctx, sess)
		testutil.FailErr(t, "profile", err)
		frozen, _, err := policy.FreezeCommandProfile(sandbox.WithSessionID(ctx, sid), profile)
		testutil.FailErr(t, "freeze actor profile", err)
		f := host.Workspace.DatabaseFrame(frozen, sess, profile)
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
		_, err = shell.Run(frozen, in)
		testutil.FailErr(t, "actor query", err)
		return out.String()
	}
	run(e.sessionID, "BEGIN;CREATE TABLE tasks(i);INSERT INTO tasks VALUES(42);COMMIT")
	return e, root, run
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
	q := e.queue
	task, ok, err := q.ReadTask(ctx, id)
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
		attempt.Action = action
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
	if ok, err := q.Complete(ctx, task, wire.WorkerResult{Status: "complete"}); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if !bytes.Equal(receipt, send(e.sessionID, &fork, true)) {
		t.Fatal("receipt after completion")
	}
	adopt := review(true, "accepted")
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
