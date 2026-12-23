package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/session/workerresults"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// failingInvestigations fails the durable worker store under a live request.
type failingInvestigations struct {
	workerresults.InvestigationAssignments
	list, transfer func() error
}

func (f failingInvestigations) InvestigationTasks(ctx context.Context, project, parent string) ([]wire.WorkerTask, error) {
	if f.list != nil {
		return nil, f.list()
	}
	return f.InvestigationAssignments.InvestigationTasks(ctx, project, parent)
}

func (f failingInvestigations) TransferInvestigation(ctx context.Context, task wire.WorkerTask, result string, from, to shell.Invocation, a workspace.Assignment) (shell.Result, error) {
	if f.transfer != nil {
		return shell.Result{Status: 1}, f.transfer()
	}
	return f.InvestigationAssignments.TransferInvestigation(ctx, task, result, from, to, a)
}

// An investigation request that names something the caller cannot use is
// invalid input. A canceled request and a failed store are neither, and each
// keeps its own status in the list, the transfer review and the transfer.
func TestInvestigationFailuresKeepTheirCause(t *testing.T) {
	e, root, _, _ := activeInvestigation(t)
	host := e.srv.Admin.SessionAdmin.Lifecycle.Sessions
	bind := func(f failingInvestigations) {
		f.InvestigationAssignments = e.investigations
		host.SetWorkerQueue(e.tasks, e.queue, f, e.queue.Branches)
	}
	path := "/v1/sessions/" + e.sessionID + "/investigations"
	send := func(ctx context.Context, body *wire.InvestigationTransfer) *httptest.ResponseRecorder {
		t.Helper()
		req := newAuthedRequest(http.MethodGet, path+"?root_id="+root, nil)
		if body != nil {
			data, err := json.Marshal(body)
			testutil.FailErr(t, "encode", err)
			req = newAuthedRequest(http.MethodPost, path, bytes.NewReader(data))
		}
		w := httptest.NewRecorder()
		e.srv.ServeHTTP(w, req.WithContext(ctx))
		return w
	}
	bind(failingInvestigations{})
	var options wire.InvestigationOptions
	testutil.FailErr(t, "decode offers", json.Unmarshal(send(t.Context(), nil).Body.Bytes(), &options))
	if len(options.Offers) != 1 || len(options.Coverage.Gaps) != 0 {
		t.Fatalf("options %+v", options)
	}
	offer := options.Offers[0]
	transfer := &wire.InvestigationTransfer{Action: "copy", Owner: offer.Owner, RootID: root, OperationID: uuid.NewString(), Digest: offer.Digest, Adopt: offer.Adopt, Destination: "copied"}

	for _, stage := range []struct {
		name string
		body *wire.InvestigationTransfer
		fail func(func() error) failingInvestigations
	}{
		{"list", nil, func(f func() error) failingInvestigations { return failingInvestigations{list: f} }},
		{"review", transfer, func(f func() error) failingInvestigations { return failingInvestigations{list: f} }},
		{"transfer", transfer, func(f func() error) failingInvestigations { return failingInvestigations{transfer: f} }},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		for _, c := range []struct {
			cause  func() error
			status int
		}{
			{func() error { return workspace.ErrUnavailable }, http.StatusBadRequest},
			{func() error { return workspace.ErrStale }, http.StatusBadRequest},
			{func() error { return errors.New("worker store failed") }, http.StatusInternalServerError},
			{func() error { cancel(); return ctx.Err() }, httpio.StatusClientClosedRequest},
		} {
			bind(stage.fail(c.cause))
			if got := send(ctx, stage.body); got.Code != c.status {
				t.Errorf("%s: status %d %s, want %d", stage.name, got.Code, got.Body.String(), c.status)
			}
		}
		cancel()
	}
}

// A worker the caller owns is reported when its database cannot be read, and
// a parent database that cannot be read is a host failure, not a bad root.
func TestInvestigationListReportsAnUnreadableWorker(t *testing.T) {
	e, root, run, id := activeInvestigation(t)
	run(e.childID, "CREATE TABLE draft(i)")
	host := e.srv.Admin.SessionAdmin.Lifecycle.Sessions
	damage := func(sid string) {
		t.Helper()
		sess, err := e.store.Sessions.Get(t.Context(), sid)
		testutil.FailErr(t, "session", err)
		profile, err := host.Profiles.PromptToolProfile(t.Context(), sess)
		testutil.FailErr(t, "profile", err)
		name := host.Workspace.DatabaseFrame(t.Context(), sess, profile).Entries()[0].Key + ".sqlite"
		var damaged int
		testutil.FailErr(t, "damage", filepath.WalkDir(e.databases, func(path string, _ os.DirEntry, err error) error {
			if err != nil || filepath.Base(path) != name {
				return err
			}
			damaged++
			f, err := os.OpenFile(path, os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			_, err = f.WriteAt(make([]byte, 100), 0)
			return errors.Join(err, f.Close())
		}))
		if damaged != 1 {
			t.Fatalf("damaged %d files for %s", damaged, sid)
		}
	}
	list := func() (int, wire.InvestigationOptions) {
		t.Helper()
		w := httptest.NewRecorder()
		e.srv.ServeHTTP(w, newAuthedRequest(http.MethodGet, "/v1/sessions/"+e.sessionID+"/investigations?root_id="+root, nil))
		var out wire.InvestigationOptions
		if w.Code == http.StatusOK {
			testutil.FailErr(t, "decode", json.Unmarshal(w.Body.Bytes(), &out))
		}
		return w.Code, out
	}
	task, _, err := e.tasks.ReadTask(t.Context(), id)
	testutil.FailErr(t, "read task", err)
	damage(e.childID)
	status, out := list()
	if status != http.StatusOK || len(out.Offers) != 0 || len(out.Coverage.Gaps) != 1 || out.Coverage.Gaps[0] != (wire.InvestigationGap{Worker: workerName(*task), Reason: wire.DatabaseGapRecovery}) {
		t.Fatalf("list with an unreadable worker = %d %+v", status, out)
	}
	damage(e.sessionID)
	if status, out := list(); status != http.StatusInternalServerError {
		t.Fatalf("list with an unreadable parent = %d %+v", status, out)
	}
}

func workerName(task wire.WorkerTask) string {
	for _, name := range []string{task.WorkerName, task.Label} {
		if name != "" {
			return name
		}
	}
	return task.AgentType
}
