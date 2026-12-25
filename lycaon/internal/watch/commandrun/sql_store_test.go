package commandrun

import (
	"reflect"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestARunnerIsKeptUntilItsSessionGoes(t *testing.T) {
	sessions := storetest.New(t, testdbseed.DefaultProjectID)
	session, err := sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	store := SQLStore{DB: sessions.DB()}
	target := Target{ProjectID: testdbseed.DefaultProjectID, SessionID: session.ID, OwnerID: "owner", CWD: "sub", Command: "cat a.txt"}
	observed := &Observation{Run: 3, Outcome: OutcomeCompleted, EndedAt: time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC), Result: &Result{ExitStatus: 1, StdoutDigest: "out", StderrDigest: "err"}}
	want := Stored{
		Key: target.Key(), Target: target,
		Runner: Runner{Runs: 3, Position: 7, Last: observed, Baseline: observed, Wanted: true, StaleRuns: 1,
			Subscribers: map[string]Subscriber{"watch": {After: 1, Used: 2, Allowance: 100}}},
		Ended: map[string]EndReason{"other": EndUnfollowed},
	}
	stored := func() []Stored {
		t.Helper()
		all, err := store.Load(t.Context())
		testutil.FailErr(t, "load", err)
		return all
	}

	testutil.FailErr(t, "save", store.Save(t.Context(), Stored{Key: want.Key, Target: target}))
	testutil.FailErr(t, "save again", store.Save(t.Context(), want))
	if got := stored(); !reflect.DeepEqual(got, []Stored{want}) {
		t.Fatalf("stored %+v, want %+v", got, want)
	}
	testutil.FailErr(t, "delete", store.Delete(t.Context(), want.Key))
	if got := stored(); len(got) != 0 {
		t.Fatalf("a deleted runner is stored: %+v", got)
	}

	testutil.FailErr(t, "save", store.Save(t.Context(), want))
	_, err = sessions.DB().ExecContext(t.Context(), `DELETE FROM sessions WHERE id = ?1`, session.ID)
	testutil.FailErr(t, "delete session", err)
	testutil.FailErr(t, "save without a session", store.Save(t.Context(), want))
	if got := stored(); len(got) != 0 {
		t.Fatalf("a runner outlived its session: %+v", got)
	}
}
