package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A worker the caller owns is reported when its database cannot be read, and
// a damaged parent database is reported as that, not as a bad root.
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
		frame, err := host.Workspace.DatabaseFrame(t.Context(), sess, profile)
		testutil.FailErr(t, "database frame", err)
		name := frame.Entries()[0].Key + ".sqlite"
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
	if status, out := list(); status != http.StatusConflict {
		t.Fatalf("list with a damaged parent = %d %+v", status, out)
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
