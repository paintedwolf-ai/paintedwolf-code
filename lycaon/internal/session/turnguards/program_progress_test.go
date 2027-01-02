package turnguards

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type programSessions map[string]*api.Session

func (s programSessions) Get(_ context.Context, id string) (*api.Session, error) { return s[id], nil }

func TestProgramProgressUsesLiveRootStoreAndWorkerFacts(t *testing.T) {
	store := programSessions{"parent": {ID: "parent"}, "child": {ID: "child", ParentSessionID: "parent", RootSessionID: "parent"}}
	owner := progresstest.New(t, "parent", "child")
	progresstest.SeedRows(t, owner, "parent", progresstest.Item{Label: "Root task"})
	progresstest.SeedRows(t, owner, "child", progresstest.Item{Label: "Child-only task"})
	svc := &Service{store: store, progress: owner}
	state, err := svc.ProgramProgressState(t.Context(), "child")
	testutil.FailErr(t, "read actual root facts", err)
	if state.SessionID != "child" || state.RootSessionID != "parent" || state.Missing || state.OpenSteps != 1 || !state.WorkerChild || state.ReviewLoopActive {
		t.Fatalf("incorrect root/session facts: %+v", state)
	}
	progresstest.UpdateRows(t, owner, "parent", progresstest.Change{ID: "p1", State: progresstest.State(progress.ProgressStateDone)})
	state, err = svc.ProgramProgressState(t.Context(), "parent")
	testutil.FailErr(t, "read current root facts", err)
	if state.Missing || state.OpenSteps != 0 || state.WorkerChild {
		t.Fatalf("stale or invented session facts: %+v", state)
	}
	// Re-reading the child must reflect the live parent rows (0 open) even though
	// the child's own store still holds an open row.
	childState, err := svc.ProgramProgressState(t.Context(), "child")
	testutil.FailErr(t, "re-read child root facts", err)
	if childState.SessionID != "child" || childState.RootSessionID != "parent" || childState.Missing || childState.OpenSteps != 0 || !childState.WorkerChild {
		t.Fatalf("child did not read live parent rows: %+v", childState)
	}
}

func TestProgramProgressRejectsMissingIdentityAndCancellation(t *testing.T) {
	for _, svc := range []*Service{nil, {}, {store: programSessions{}}, {store: programSessions{"requested": {ID: "other"}}}} {
		if _, err := svc.ProgramProgressState(t.Context(), "requested"); err == nil {
			t.Fatal("missing or mismatched session facts admitted")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := (&Service{}).ProgramProgressState(ctx, "session"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation lost: %v", err)
	}
}

func TestClassifyTurnAdoption_InconsistentProgressKindAndPayload(t *testing.T) {
	t.Parallel()

	intent := api.Message{ID: "u-1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Do work"}

	// Progress update kind without payload still classifies as adopted (kind-first).
	kindOnly := []api.Message{
		intent,
		{ID: "p-1", Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, Kind: api.MessageKindProgressUpdate},
	}
	if got := classifyTurnAdoption(kindOnly, nil); got != turnAdoptionAdopted {
		t.Fatalf("kind-only progress update = %v, want turnAdoptionAdopted", got)
	}

	// ProgressUpdate payload on a non-progress-update kind must not classify as adopted.
	payloadOnly := []api.Message{
		intent,
		{
			ID:             "n-1",
			Role:           api.MessageRoleAssistant,
			Origin:         api.MessageOriginModel,
			Kind:           api.MessageKindAgentNote,
			ProgressUpdate: &api.ProgressUpdateMeta{},
		},
	}
	if got := classifyTurnAdoption(payloadOnly, nil); got != turnAdoptionNone {
		t.Fatalf("payload-only non-progress kind = %v, want turnAdoptionNone", got)
	}
}

type unreadableAccounts struct {
	progressclosure.Accounts
	err error
}

func (a unreadableAccounts) ReadSnapshot(context.Context) (*sql.Tx, error) { return nil, a.err }

// A checklist, or a result it waits for, that cannot be read is neither missing nor
// settled. It stops what depends on it with what went wrong, and nothing else, so
// that other work and the recovery itself stay possible.
func TestUnreadProgressStopsOnlyWhatDependsOnIt(t *testing.T) {
	offline := errors.New("store offline")
	for fact, lose := range map[string]func(*Service){
		"checklist": func(m *Service) { m.SetProgress(&stubProgress{err: offline}) },
		"waits":     func(m *Service) { m.ProgressClosure = progressclosure.New(unreadableAccounts{err: offline}) },
	} {
		for tool, gated := range map[string]bool{"write": true, "restore_version": true, "read": false, "result_acknowledgements.insert": false} {
			for _, child := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/worker=%v", fact, tool, child), func(t *testing.T) {
					svc := preInvokeService(t, stubState{})
					owner := progresstest.New(t, "coord-1")
					progresstest.SeedRows(t, owner, "coord-1", progresstest.Item{Label: "Deliver"})
					svc.SetProgress(owner)
					lose(svc)
					sess := &api.Session{ID: "coord-1", Posture: api.SessionPostureBuild}
					if child {
						sess = &api.Session{ID: "child", ParentSessionID: "coord-1", RootSessionID: "coord-1", Posture: api.SessionPostureBuild}
					}
					_, _, err := svc.BeforeTool(t.Context(), sess, nil, tool, map[string]any{})
					if stopped := gated && !child; stopped != errors.Is(err, offline) || !stopped && err != nil {
						t.Fatalf("stopped = %v, want %v", err, stopped)
					}
				})
			}
		}
	}
}
