package hitl_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/authzcontext"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func commandCheckpoint(sessionID string) hitl.CheckpointRequest {
	return hitl.CheckpointRequest{
		SessionID: sessionID, Kind: api.CheckpointKindToolApproval, Type: hitl.DecisionTypeApprove,
		Title: "Approve command",
		ProposedAction: &hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool: "command",
				Args: map[string]any{"command": "echo hi"},
			},
		},
	}
}

func storedResolver(t *testing.T, sqlDB db.Handle, checkpointID string) (resolvedBy string, personID sql.NullString) {
	t.Helper()
	testutil.FailErr(t, "read checkpoint resolution", sqlDB.QueryRowContext(context.Background(),
		`SELECT resolved_by, resolved_by_person_id FROM checkpoints WHERE id = ?`, checkpointID).Scan(&resolvedBy, &personID))
	return resolvedBy, personID
}

func hostOwner(t *testing.T, sqlDB db.Handle) people.Person {
	t.Helper()
	return people.Person{ID: testdbseed.OwnerID(t, sqlDB), Role: api.PersonRoleOwner}
}

func TestAnsweringACheckpointRecordsTheCallerInTheRowAndLedger(t *testing.T) {
	sqlDB, mgr, sessionID := newTestManager(t)
	insertSession(t, sqlDB, sessionID)
	owner := hostOwner(t, sqlDB)
	ctx := people.WithCaller(context.Background(), owner)
	resp, err := requestExplicitApprovalCheckpoint(t, ctx, mgr, commandCheckpoint(sessionID))
	testutil.FailErr(t, "request checkpoint", err)
	approveCurrentOption(t, ctx, mgr, sessionID, resp.CheckpointID)

	resolvedBy, personID := storedResolver(t, sqlDB, resp.CheckpointID)
	if resolvedBy != "human" || personID.String != owner.ID {
		t.Fatalf("checkpoint resolution = %q by %q, want human by %q", resolvedBy, personID.String, owner.ID)
	}
	decisions := eventsByAction(sessionEvents(t, sqlDB, sessionID), authzcontext.EventActionApprovalDecision)
	if len(decisions) != 1 || decisions[0].ResolverPersonID != owner.ID {
		t.Fatalf("approval decisions = %+v, want one resolved by %q", decisions, owner.ID)
	}
}

func TestStoppingRecordsThePersonAndExpiryRecordsNobody(t *testing.T) {
	sqlDB, mgr, sessionID := newTestManager(t)
	insertSession(t, sqlDB, sessionID)
	owner := hostOwner(t, sqlDB)
	ctx := context.Background()

	stopped, err := requestExplicitApprovalCheckpoint(t, ctx, mgr, commandCheckpoint(sessionID))
	testutil.FailErr(t, "request stopped checkpoint", err)
	testutil.FailErr(t, "stop session", mgr.CancelPendingForSession(people.WithCaller(ctx, owner), sessionID, "stopped"))
	if by, person := storedResolver(t, sqlDB, stopped.CheckpointID); by != "user_stop" || person.String != owner.ID {
		t.Fatalf("stop resolution = %q by %q, want user_stop by the stopping person", by, person.String)
	}

	mgr.SetCheckpointExpiry(func() time.Duration { return 10 * time.Millisecond })
	expiring, err := requestExplicitApprovalCheckpoint(t, ctx, mgr, commandCheckpoint(sessionID))
	testutil.FailErr(t, "request expiring checkpoint", err)
	for {
		final, err := mgr.PollCheckpoint(ctx, expiring.CheckpointID)
		testutil.FailErr(t, "poll expiring checkpoint", err)
		if final.Status == api.CheckpointStatusExpired {
			break
		}
		if t.Context().Err() != nil {
			t.Fatal("checkpoint never expired")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if by, person := storedResolver(t, sqlDB, expiring.CheckpointID); by != "expiry" || person.Valid {
		t.Fatalf("expiry resolution = %q by %q, want expiry by nobody", by, person.String)
	}
	decisions := eventsByAction(sessionEvents(t, sqlDB, sessionID), authzcontext.EventActionApprovalDecision)
	if len(decisions) != 2 {
		t.Fatalf("approval decisions = %d (%+v), want exactly 2 (user_stop and expiry)", len(decisions), decisions)
	}
	byCheckpoint := make(map[string]authzcontext.Event, len(decisions))
	for _, event := range decisions {
		var detail authzcontext.EventDetail
		testutil.FailErr(t, "unmarshal approval decision detail", json.Unmarshal([]byte(event.DetailJSON), &detail))
		if detail.CheckpointID == "" {
			t.Fatalf("decision event missing checkpoint_id: %+v", event)
		}
		byCheckpoint[detail.CheckpointID] = event
	}
	stopEvent, ok := byCheckpoint[stopped.CheckpointID]
	if !ok {
		t.Fatalf("missing user_stop decision for checkpoint %q in %+v", stopped.CheckpointID, decisions)
	}
	if stopEvent.ResolvedBy != authzcontext.ResolvedByUserStop || stopEvent.ResolverPersonID != owner.ID {
		t.Fatalf("stop decision = {resolved_by:%q person:%q}, want {user_stop %q}", stopEvent.ResolvedBy, stopEvent.ResolverPersonID, owner.ID)
	}
	expiryEvent, ok := byCheckpoint[expiring.CheckpointID]
	if !ok {
		t.Fatalf("missing expiry decision for checkpoint %q in %+v", expiring.CheckpointID, decisions)
	}
	if expiryEvent.ResolvedBy != authzcontext.ResolvedByExpiry || expiryEvent.ResolverPersonID != "" {
		t.Fatalf("expiry decision = {resolved_by:%q person:%q}, want {expiry \"\"}", expiryEvent.ResolvedBy, expiryEvent.ResolverPersonID)
	}
}

func TestStopNoPersonRequestedIsTheHosts(t *testing.T) {
	sqlDB, mgr, sessionID := newTestManager(t)
	insertSession(t, sqlDB, sessionID)
	ctx := context.Background()

	resp, err := requestExplicitApprovalCheckpoint(t, ctx, mgr, commandCheckpoint(sessionID))
	testutil.FailErr(t, "request checkpoint", err)
	testutil.FailErr(t, "stop session without a caller", mgr.CancelPendingForSession(ctx, sessionID, ""))
	if by, person := storedResolver(t, sqlDB, resp.CheckpointID); by != "host_stop" || person.Valid {
		t.Fatalf("stop resolution = %q by %q, want host_stop by nobody", by, person.String)
	}
	decisions := eventsByAction(sessionEvents(t, sqlDB, sessionID), authzcontext.EventActionApprovalDecision)
	if len(decisions) != 1 || decisions[0].ResolvedBy != authzcontext.ResolvedByHostStop || decisions[0].ResolverPersonID != "" {
		t.Fatalf("host stop decision = %+v, want host_stop with no person", decisions)
	}
}

func TestAnsweringWithoutACallerIsRefusedBeforeTheStore(t *testing.T) {
	sqlDB, mgr, sessionID := newTestManager(t)
	insertSession(t, sqlDB, sessionID)
	ctx := context.Background()

	resp, err := requestExplicitApprovalCheckpoint(t, ctx, mgr, commandCheckpoint(sessionID))
	testutil.FailErr(t, "request checkpoint", err)
	mgr.Authority.SetApprovalAuthorityInstaller(noopApprovalInstaller{})
	_, err = mgr.Authority.ResolveApprovalOption(ctx, sessionID, resp.CheckpointID, "approve_current_action")
	if !errors.Is(err, people.ErrNoDecidingPerson) {
		t.Fatalf("answer without a caller err = %v, want %v", err, people.ErrNoDecidingPerson)
	}
	var status string
	testutil.FailErr(t, "read checkpoint", sqlDB.QueryRowContext(ctx,
		`SELECT status FROM checkpoints WHERE id = ?`, resp.CheckpointID).Scan(&status))
	if status != "pending" {
		t.Fatalf("refused answer left the checkpoint %s", status)
	}
}
