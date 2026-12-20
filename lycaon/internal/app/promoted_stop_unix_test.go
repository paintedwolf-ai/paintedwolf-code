//go:build unix

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	hostapi "github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/api/contractfixture"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/watch"
)

func TestAbortParkedPromotedCommandReapsTreeAndSettlesWait(t *testing.T) {
	ctx := t.Context()
	f := programtest.New(t, programtest.Options{})
	cluster := store.NewSQL(f.Database)
	mgr := session.NewHost(cluster, session.Models{Limits: settings.DefaultSessionLimits()}, nil)
	mgr.SetBackgroundRegistry(f.Background)
	watches := watch.NewStore(f.Database, nil, watch.ProjectRootAuthority(f.Database))
	mgr.Stops.SetWatchStop(watchTreeStopAdapter{store: watches})
	srv := contractfixture.NewServerForTest(t, hostapi.Dependencies{Core: hostapi.CoreDependencies{Database: f.Database, Store: cluster, Projects: project.NewSQLRegistry(f.Database), Sessions: mgr}})
	f.Runtime.DerivedWatches = derivedCommandWatchAdapter{store: watches}
	clock := programtest.NewManualClock()
	f.Runtime.Clock = clock
	testutil.FailErr(t, "write supervised tree fixture", os.WriteFile(filepath.Join(f.Dir, "run.sh"), []byte("sleep 180 &\necho $$ $! > pids\nwait\n"), 0600))
	type result struct {
		body string
		err  error
	}
	done := make(chan result, 1)
	go func() { body, err := f.Call(t, ctx, "sh run.sh"); done <- result{body, err} }()
	other, err := f.Background.StartProgram(ctx, bgprocess.ProgramJobSpec{SessionID: "other-session", Continued: true, CommandLine: "unrelated", Run: func(ctx context.Context, _ io.Writer, _ io.Writer) (bgprocess.ProgramJobResult, error) {
		<-ctx.Done()
		return bgprocess.ProgramJobResult{}, ctx.Err()
	}})
	testutil.FailErr(t, "start other session", err)
	var parent, child int
	testutil.WaitFor(t, "shell and child start", func() bool {
		select {
		case early := <-done:
			t.Fatalf("program returned before handoff: %s, %v", early.body, early.err)
		default:
		}
		v, err := os.ReadFile(filepath.Join(f.Dir, "pids"))
		if err != nil {
			return false
		}
		_, err = fmt.Sscan(string(v), &parent, &child)
		return err == nil && parent > 0 && child > 0 && clock.Pending() > 0
	})
	if runtime.GOOS == "linux" {
		parent, child = hostFixturePIDs(t, f.Dir, parent, child)
	}
	clock.Advance(toolcontract.ProgramInlineWait + time.Second)
	resultMsg := testutil.Receive(t, "program handoff", done)
	testutil.FailErr(t, "promote program", resultMsg.err)
	var running command.RunningProgramResult
	testutil.FailErr(t, "read handoff", json.Unmarshal([]byte(resultMsg.body), &running))
	if running.WaitCondition == nil {
		t.Fatalf("missing watch handoff: %s", resultMsg.body)
	}
	owner := watch.Owner{Kind: watch.OwnerSession, SessionID: f.Session, ProjectID: testdbseed.DefaultProjectID}
	park, err := watches.SelectOrPark(ctx, watch.SelectRequest{Owner: owner, Handles: []string{running.WatchHandle}, AllowPark: true, ParkLease: awaitstore.Lease{SessionID: f.Session, ProjectID: owner.ProjectID, RootSessionID: f.Session, ToolCallID: "wait-1", Deadline: time.Now().Add(time.Hour), UntilComplete: true, Conditions: []awaitstore.Condition{*running.WaitCondition}}})
	testutil.FailErr(t, "park wait", err)
	if !park.Parked {
		t.Fatal("wait did not park")
	}
	for range 2 {
		response := contractfixture.PostWorktreeJSON(t, srv, "/v1/sessions/"+f.Session+"/abort", map[string]string{"reason": "user stopped"})
		if response.Code != http.StatusOK {
			t.Fatalf("stop: %d %s", response.Code, response.Body.String())
		}
	}
	testutil.WaitFor(t, "owned shell and child exit", func() bool { return !osprocess.Alive(parent) && !osprocess.Alive(child) })
	otherState, err := f.Background.Snapshot(ctx, "other-session", other, 0)
	testutil.FailErr(t, "other session job", err)
	if otherState.HasExit {
		t.Fatal("other session job stopped")
	}
	snapshot, err := f.Background.Snapshot(ctx, f.Session, running.Handle, 0)
	testutil.FailErr(t, "terminal handle", err)
	if !snapshot.HasExit || snapshot.TerminationReason != bgprocess.TerminationStoppedByUser {
		t.Fatalf("process after stop: %+v", snapshot)
	}
	var filename string
	testutil.FailErr(t, "locate disposable database", f.Database.QueryRowContext(ctx, "SELECT file FROM pragma_database_list WHERE name='main'").Scan(&filename))
	reopened := testdbfixture.OpenPath(t, filename)
	view, err := watch.NewStore(reopened, nil, watch.ProjectRootAuthority(reopened)).Inspect(ctx, owner, running.WatchHandle)
	testutil.FailErr(t, "reopened watch", err)
	var state, leaseStatus string
	testutil.FailErr(t, "reopened canceled wait", reopened.QueryRowContext(ctx, "SELECT status FROM wait_leases WHERE id=?", park.Lease.ID).Scan(&leaseStatus))
	testutil.FailErr(t, "read terminal program", reopened.QueryRowContext(ctx, "SELECT state FROM invocation_programs WHERE id=?", running.ProgramID).Scan(&state))
	if state != "interrupted" || view.Outcome != watch.OutcomeCanceled || leaseStatus != "canceled" {
		t.Fatalf("program=%s watch=%s wait=%s", state, view.Outcome, leaseStatus)
	}
}

// A sandbox PID namespace can assign an unrelated host PID the same number.
// Identify each test process by its private working directory and namespace PID.
func hostFixturePIDs(t *testing.T, dir string, parent, child int) (int, int) {
	t.Helper()
	workspace, err := os.Stat(dir)
	testutil.FailErr(t, "stat fixture workspace", err)
	processes, err := filepath.Glob("/proc/[0-9]*/cwd")
	testutil.FailErr(t, "enumerate processes", err)
	var hostParent, hostChild int
	for _, cwd := range processes {
		actual, err := os.Stat(cwd)
		if err != nil || !os.SameFile(actual, workspace) {
			continue
		}
		entry := filepath.Dir(cwd)
		status, err := os.ReadFile(filepath.Join(entry, "status"))
		if err != nil {
			continue
		}
		for line := range strings.SplitSeq(string(status), "\n") {
			if !strings.HasPrefix(line, "NSpid:") {
				continue
			}
			values := strings.Fields(line)
			innermost, err := strconv.Atoi(values[len(values)-1])
			testutil.FailErr(t, "read namespace PID", err)
			host, err := strconv.Atoi(filepath.Base(entry))
			testutil.FailErr(t, "read host PID", err)
			switch innermost {
			case parent:
				hostParent = host
			case child:
				hostChild = host
			}
		}
	}
	if hostParent == 0 || hostChild == 0 {
		t.Fatalf("could not identify owned shell and child in host process table: namespace %d/%d host %d/%d", parent, child, hostParent, hostChild)
	}
	return hostParent, hostChild
}
