package store

import (
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPortableRecoveryClaimSurvivesCheckpointsAndRestart(t *testing.T) {
	ctx := t.Context()
	st := openTurnSQLStore(t)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	input := TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: TurnOriginUser, InputJSON: "{}"}
	exec, err := st.Turns.BeginTurn(ctx, input)
	testutil.FailErr(t, "begin human turn", err)
	claim := func(attempt, call string) bool {
		ok, err := st.Turns.ClaimPortableRecovery(ctx, exec.Turn.ID, attempt, call)
		if err != nil {
			t.Errorf("claim: %v", err)
		}
		return ok
	}
	if claim("stale", "call") || claim(exec.Attempt.ID, "") {
		t.Fatal("reserved without a live call and attempt")
	}
	var wg sync.WaitGroup
	results := make(chan bool, 2)
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); results <- claim(exec.Attempt.ID, "failed-call") }()
	}
	wg.Wait()
	if <-results == <-results {
		t.Fatal("expected exactly one reservation")
	}
	testutil.FailErr(t, "cross model checkpoint", st.Turns.CheckpointTurn(ctx, exec.Turn.ID, exec.Attempt.ID, TurnPhaseTools, `{"model_output_id":"next"}`))
	if claim(exec.Attempt.ID, "later-call") {
		t.Fatal("fresh phase duplicated recovery")
	}
	resumed, err := st.Turns.RecoverTurnsForSession(ctx, sess.ID)
	testutil.FailErr(t, "recover interrupted turns", err)
	if len(resumed) != 0 {
		t.Fatalf("restarted consumed recovery: %+v", resumed)
	}
	status, err := st.Turns.LatestTurnStatus(ctx, sess.ID)
	testutil.FailErr(t, "recovered status", err)
	if status != TurnStatusInterrupted {
		t.Fatalf("turn status %s", status)
	}
	newTurn, err := st.Turns.BeginTurn(ctx, input)
	testutil.FailErr(t, "begin new human request", err)
	ok, err := st.Turns.ClaimPortableRecovery(ctx, newTurn.Turn.ID, newTurn.Attempt.ID, "new-call")
	testutil.FailErr(t, "claim new request", err)
	if !ok {
		t.Fatal("separate new request cannot recover")
	}
}
