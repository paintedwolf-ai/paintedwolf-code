package session

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	sessioncheckpoint "github.com/lycaon/lycaon/internal/session/checkpoint"
	"github.com/lycaon/lycaon/internal/session/checkpointcontrol"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/checkpointrefs"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Queued prompts belong to the discarded timeline.
func TestRewindClearsTheNextTurnQueue(t *testing.T) {
	mgr, sessionID, _, repositories := newCheckpointTestSession(t)
	ctx := context.Background()

	_, err := mgr.Submissions.Prompt(ctx, sessionID, "the ask")
	testutil.FailErr(t, "prompt", err)
	anchor := visibleUserMessageIDs(t, mgr, sessionID)[0]

	mgr.RewindRuntime.Queue.AppendOrdered(sessionID, "", testutil.HostOwner().ID, "queued follow-up", 0, time.Time{}, nil)
	if got := mgr.Chats.Drafts.Snapshot(sessionID); len(got.QueueItems) != 1 {
		t.Fatalf("queue setup failed: %d items", len(got.QueueItems))
	}

	operationID := uuid.NewString()
	first, err := rewindTest(t, mgr, repositories, ctx, operationID, sessionID, anchor)
	testutil.FailErr(t, "rewind", err)

	if got := mgr.Chats.Drafts.Snapshot(sessionID); len(got.QueueItems) != 0 {
		t.Fatalf("queue still holds %d item(s) after rewind", len(got.QueueItems))
	}
	replayed, err := rewindTest(t, mgr, repositories, ctx, operationID, sessionID, anchor)
	testutil.FailErr(t, "replay rewind", err)
	if !reflect.DeepEqual(replayed, first) {
		t.Fatalf("rewind replay = %+v, want exact %+v", replayed, first)
	}
	if _, err := rewindTest(t, mgr, repositories, ctx, operationID, sessionID, uuid.NewString()); !errors.Is(err, checkpointcontrol.ErrRewindOperationConflict) {
		t.Fatalf("rewind operation reuse = %v, want checkpointcontrol.ErrRewindOperationConflict", err)
	}
}

// Removing the open anchor resets pre-image capture for the next prompt.
func TestRewindClosesTheCaptureInterval(t *testing.T) {
	mgr, sessionID, dir, repositories := newCheckpointTestSession(t)
	ctx := context.Background()

	_, err := mgr.Submissions.Prompt(ctx, sessionID, "the ask")
	testutil.FailErr(t, "prompt", err)
	anchor := visibleUserMessageIDs(t, mgr, sessionID)[0]
	mgr.Chats.Captures.RecordPrimaryMutation(ctx, sessionID, "", "foo.go")

	_, err = rewindTest(t, mgr, repositories, ctx, uuid.NewString(), sessionID, anchor)
	testutil.FailErr(t, "rewind", err)

	checkpoint := sessioncheckpoint.New(mgr.Workspace.DataDir, dir, repositories.Checkpoints)
	mgr.Chats.Captures.RecordPrimaryMutation(ctx, sessionID, "", "foo.go")
	if _, err := checkpoint.Load(ctx, sessionID, anchor); !errors.Is(err, checkpointrefs.ErrMissing) {
		t.Fatalf("capture recreated the rewound anchor: %v", err)
	}
	_, err = mgr.Submissions.Prompt(ctx, sessionID, "the next ask")
	testutil.FailErr(t, "start next capture interval", err)
	nextAnchor := visibleUserMessageIDs(t, mgr, sessionID)[0]
	mgr.Chats.Captures.RecordPrimaryMutation(ctx, sessionID, "", "foo.go")
	captured, err := checkpoint.Load(ctx, sessionID, nextAnchor)
	testutil.FailErr(t, "load next capture interval", err)
	if _, ok := captured.Paths["foo.go"]; !ok {
		t.Fatal("the next turn skipped the path's pre-image")
	}

}

// Rewind restores project decisions and the format marker published with them.
func TestRewindUndoesTurnChangesToTheProjectOverlay(t *testing.T) {
	mgr, sessionID, dir, repositories := newCheckpointTestSession(t)
	ctx := context.Background()
	blueprint := settingsoverlay.DirName() + "/blueprints/feature.md"
	ignores := settingsoverlay.DirName() + "/ignores.yaml"
	formatMarker := settingsoverlay.Rel(settingsoverlay.FormatFileName)
	abs := func(rel string) string { return filepath.Join(dir, filepath.FromSlash(rel)) }
	testutil.FailErr(t, "mkdir blueprints", os.MkdirAll(filepath.Dir(abs(blueprint)), 0o755))
	testutil.FailErr(t, "seed blueprint", os.WriteFile(abs(blueprint), []byte("# original plan\n"), 0o644))

	_, err := mgr.Submissions.Prompt(ctx, sessionID, "rewrite the plan and quiet that finding")
	testutil.FailErr(t, "prompt", err)
	anchor := visibleUserMessageIDs(t, mgr, sessionID)[0]

	mgr.Chats.Captures.RecordPrimaryMutation(ctx, sessionID, "", blueprint)
	testutil.FailErr(t, "turn rewrites the plan", os.WriteFile(abs(blueprint), []byte("# agent plan\n"), 0o644))
	mgr.Chats.Captures.RecordPrimaryMutation(ctx, sessionID, "", formatMarker)
	testutil.FailErr(t, "publish ignore format", settingsoverlay.EnsureCurrentFormat(dir))
	mgr.Chats.Captures.RecordPrimaryMutation(ctx, sessionID, "", ignores)
	testutil.FailErr(t, "turn accepts a finding",
		os.WriteFile(abs(ignores), []byte("version: 1\nfindings:\n  - path: test/**\n    reason: reviewed fixture\n"), 0o644))
	testutil.FailErr(t, "validate current overlay", settingsoverlay.CheckFormat(dir))
	recordRewindTestEffect(t, mgr, repositories, sessionID, blueprint, []byte("# original plan\n"), []byte("# agent plan\n"), api.SourceChangeOpWrite)
	for _, rel := range []string{formatMarker, ignores} {
		raw, err := os.ReadFile(abs(rel))
		testutil.FailErr(t, "read overlay", err)
		recordRewindTestEffect(t, mgr, repositories, sessionID, rel, nil, raw, api.SourceChangeOpCreate)
	}

	result, err := rewindTest(t, mgr, repositories, ctx, uuid.NewString(), sessionID, anchor)
	testutil.FailErr(t, "rewind", err)

	got, err := os.ReadFile(abs(blueprint))
	testutil.FailErr(t, "read blueprint", err)
	if string(got) != "# original plan\n" {
		t.Fatalf("blueprint = %q, want the pre-turn plan restored", got)
	}
	if _, err := os.Stat(abs(ignores)); !os.IsNotExist(err) {
		t.Fatal("a risk acceptance the rewound turn added is still standing")
	}
	if _, err := os.Stat(abs(formatMarker)); !os.IsNotExist(err) {
		t.Fatal("the rewound turn's format marker remains")
	}
	format, err := settingsoverlay.ReadFormat(dir)
	testutil.FailErr(t, "read restored format", err)
	if format != 1 {
		t.Fatalf("restored overlay format = %d, want 1", format)
	}
	if len(result.RestoredPaths) != 3 {
		t.Fatalf("RestoredPaths = %v, want all three overlay paths", result.RestoredPaths)
	}
}

// Rewind and active writes are mutually exclusive.
func TestRewindRefusesWhileBusy(t *testing.T) {
	mgr, sessionID, _, repositories := newCheckpointTestSession(t)
	ctx := context.Background()

	_, err := mgr.Submissions.Prompt(ctx, sessionID, "the ask")
	testutil.FailErr(t, "prompt", err)
	anchor := visibleUserMessageIDs(t, mgr, sessionID)[0]

	testutil.FailErr(t, "mark busy", repositories.Sessions.SetSessionStatus(ctx, sessionID, api.SessionStatusBusy))
	_, err = rewindTest(t, mgr, repositories, ctx, uuid.NewString(), sessionID, anchor)
	if err == nil {
		t.Fatal("rewind succeeded on a busy session")
	}
	if !errors.Is(err, checkpointcontrol.ErrSessionNotIdle) {
		t.Fatalf("err = %v, want checkpointcontrol.ErrSessionNotIdle", err)
	}
}

// Rewind clears separately persisted progress while preserving monotonic row IDs.
func TestRewindClearsTheProgressChecklist(t *testing.T) {
	mgr, sessionID, _, repositories := newCheckpointTestSession(t)
	testdbseed.InsertWorkflowRun(t, repositories.DB(), "run-"+sessionID, sessionID, testdbseed.DefaultProjectID)
	store := progress.NewSQLStore(repositories.DB(), repositories)
	mgr.SetProgressStore(store)
	ctx := context.Background()

	_, err := mgr.Submissions.Prompt(ctx, sessionID, "the ask")
	testutil.FailErr(t, "prompt", err)
	anchor := visibleUserMessageIDs(t, mgr, sessionID)[0]

	firstOutcome, err := store.Apply(ctx, sessionID, progress.Mutation{
		Replace: []progress.RowSpec{{Label: "ship the thing", State: "done"}, {Label: "verify"}},
	}, progress.ApplyOptions{})
	testutil.FailErr(t, "apply first plan", err)
	if len(firstOutcome.Snapshot.Rows) != 2 || firstOutcome.Snapshot.Rows[0].ID != "p1" || firstOutcome.Snapshot.Rows[1].ID != "p2" {
		t.Fatalf("first plan rows = %+v, want [p1 p2]", firstOutcome.Snapshot.Rows)
	}

	_, err = rewindTest(t, mgr, repositories, ctx, uuid.NewString(), sessionID, anchor)
	testutil.FailErr(t, "rewind", err)

	cleared, err := mgr.RewindRuntime.Progress.Snapshot(t.Context(), sessionID)
	testutil.FailErr(t, "snapshot after rewind", err)
	if len(cleared.Rows) != 0 || cleared.DocumentVersion() <= firstOutcome.Snapshot.DocumentVersion() {
		t.Fatalf("progress after rewind = %+v, want empty rows and bumped version > %d", cleared, firstOutcome.Snapshot.DocumentVersion())
	}

	secondOutcome, err := store.Apply(ctx, sessionID, progress.Mutation{
		Replace: []progress.RowSpec{{Label: "new plan"}},
	}, progress.ApplyOptions{})
	testutil.FailErr(t, "apply second plan", err)
	if len(secondOutcome.Snapshot.Rows) != 1 || secondOutcome.Snapshot.Rows[0].ID != "p3" {
		t.Fatalf("post-rewind rows = %+v, want [p3]", secondOutcome.Snapshot.Rows)
	}

	done := progress.ProgressStateDone
	var rejected *progress.MutationRejection
	if _, err := store.Apply(ctx, sessionID, progress.Mutation{
		Update: []progress.UpdateRowSpec{{ID: "p1", State: &done}},
	}, progress.ApplyOptions{}); !errors.As(err, &rejected) || rejected.Code != policycode.ProgressItemNotFound {
		t.Fatalf("pre-rewind p1 update err = %v, want PROGRESS_ITEM_NOT_FOUND", err)
	}
}

func TestHostRewindRefusesPreviewAndApplyWhenWorkerStateReadFails(t *testing.T) {
	ctx := t.Context()
	rawDB := testdbfixture.Open(t, "host-rewind-unknown-workers.db")
	repos := sessionstore.NewSQL(rawDB)
	mgr := NewHost(repos, Models{Limits: settings.DefaultSessionLimits()}, nil)

	sessionID := "sess-unknown-workers"
	testdbseed.InsertSession(t, rawDB, sessionID, testdbseed.DefaultProjectID)
	anchor := api.Message{
		ID: "u-anchor", Role: api.MessageRoleUser, Content: "hello",
		Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser,
		TrustTier: api.ContentTrustTierTrusted,
	}
	testutil.FailErr(t, "append anchor", repos.Transcript.AppendMessages(ctx, sessionID, anchor))

	// Wire an unreadable worker ledger through the production worker port so
	// workerState.ForSession returns WorkersInFlight==0 with WorkerReadUnknown==true.
	mgr.Workers.State.SetWorkers(unreadableWorkerLedger{})

	if _, err := mgr.Chats.Rewinds.PreviewRewind(ctx, sessionID, anchor.ID); !errors.Is(err, checkpointcontrol.ErrSessionNotIdle) {
		t.Fatalf("PreviewRewind with unreadable worker list = %v, want ErrSessionNotIdle", err)
	}
	if _, err := mgr.Chats.Rewinds.RewindToPrompt(ctx, uuid.NewString(), sessionID, anchor.ID, "dummy-digest"); !errors.Is(err, checkpointcontrol.ErrSessionNotIdle) {
		t.Fatalf("RewindToPrompt with unreadable worker list = %v, want ErrSessionNotIdle", err)
	}
}

type unreadableWorkerLedger struct{}

var _ workeroutcomes.CycleLedger = unreadableWorkerLedger{}

func (unreadableWorkerLedger) ListBySession(context.Context, string, string, ...api.WorkerStatus) ([]api.WorkerTask, error) {
	return nil, errors.New("worker ledger unreadable")
}

func (unreadableWorkerLedger) ListPendingOutcomes(context.Context) ([]api.WorkerTask, error) {
	return nil, errors.New("worker ledger unreadable")
}

func (unreadableWorkerLedger) ListPendingOutcomesForParent(context.Context, string, string) ([]api.WorkerTask, error) {
	return nil, errors.New("worker ledger unreadable")
}

func (unreadableWorkerLedger) ListPendingOverlaysForParent(context.Context, string, string) ([]api.WorkerTask, error) {
	return nil, errors.New("worker ledger unreadable")
}

func (unreadableWorkerLedger) ReadTask(context.Context, string) (*api.WorkerTask, bool, error) {
	return nil, false, errors.New("worker ledger unreadable")
}

func (unreadableWorkerLedger) ParentGeneration(context.Context, string) (int64, error) {
	return 0, errors.New("worker ledger unreadable")
}

func (unreadableWorkerLedger) Get(string) (*api.WorkerTask, bool) {
	return nil, false
}
