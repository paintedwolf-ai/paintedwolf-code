package checkpointcontrol

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	sessioncheckpoint "github.com/lycaon/lycaon/internal/session/checkpoint"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourcerewind"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Startup reclaims anchors left behind after the rewind commit.
func TestSweepCommittedRewindsReclaimsOrphanedAnchor(t *testing.T) {
	rewinds, repository, ledger, sessionID, dir := newRewindControlFixture(t)
	owner, err := repository.People.HostOwner(t.Context())
	testutil.FailErr(t, "host owner", err)
	ctx := people.WithCaller(t.Context(), owner)

	anchor := api.Message{
		ID: "u-sweep", Role: api.MessageRoleUser, Content: "change file",
		Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser,
		TrustTier: api.ContentTrustTierTrusted,
	}
	testutil.FailErr(t, "append", repository.Transcript.AppendMessages(ctx, sessionID, anchor))

	path := filepath.Join(dir, "file.txt")
	testutil.FailErr(t, "seed", os.WriteFile(path, []byte("before"), 0o640))
	cpStore := sessioncheckpoint.New(rewinds.captures.dataDir, dir, repository.Checkpoints)
	_, err = cpStore.Open(t.Context(), sessionID, anchor.ID)
	testutil.FailErr(t, "open checkpoint", err)
	testutil.FailErr(t, "capture", cpStore.CapturePreImage(t.Context(), sessionID, anchor.ID, "file.txt", ""))
	testutil.FailErr(t, "turn writes", os.WriteFile(path, []byte("after"), 0o640))
	project, err := rewinds.rewindProject(ctx, sessionID)
	testutil.FailErr(t, "resolve project", err)
	turnSource, err := repository.Transcript.ReadSourceTurn(ctx, sessionID, 0)
	turn := turnSource.Number
	testutil.FailErr(t, "resolve turn", err)
	testutil.FailErr(t, "record effect", ledger.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: project.Roots[0].ID, Path: "file.txt"}, ProjectID: project.ID, Op: api.SourceChangeOpWrite, Origin: api.SourceChangeOriginAgent, SessionID: sessionID, Turn: turn, Before: []byte("before"), After: []byte("after")}))

	rootID, err := sessiontree.RootOf(ctx, repository.Sessions, sessionID)
	testutil.FailErr(t, "read chat", err)
	// The existence check below fails loudly if this checkpoint layout changes.
	anchorDir := filepath.Join(enginepaths.ProjectCheckpointDir(enginepaths.SessionCheckpointsRootUnder(rewinds.captures.dataDir), filepath.Clean(dir)), "anchors", rootID, anchor.ID)
	if _, err := os.Stat(anchorDir); err != nil {
		t.Fatalf("anchor dir missing before rewind: %v", err)
	}

	msgs, err := repository.Transcript.GetMessages(ctx, sessionID)
	testutil.FailErr(t, "get messages", err)
	anchorIDs := eligibleAnchorIDsFrom(msgs, anchor.ID)
	operationID := uuid.NewString()
	result := &RewindResult{}
	// Stop after commit to leave anchor cleanup pending.
	_, err = rewinds.executeRewind(ctx, cpStore, rootID, operationID, rewindInputDigest(sessionID, anchor.ID), sessionID, anchor.ID, anchorIDs, controlPreviewDigest(t, rewinds, ctx, sessionID, anchor.ID), result)
	testutil.FailErr(t, "execute rewind", err)

	if _, err := os.Stat(anchorDir); err != nil {
		t.Fatalf("anchor dir missing right after commit (test setup invalid): %v", err)
	}

	testutil.FailErr(t, "sweep committed rewinds", rewinds.sweepCommittedRewinds(ctx))

	if _, err := os.Stat(anchorDir); !os.IsNotExist(err) {
		t.Fatalf("anchor dir still present after sweep, err=%v", err)
	}

	// Retained receipts remain available for retries.
	op, err := repository.Rewind.GetRewindOperation(ctx, operationID)
	testutil.FailErr(t, "get rewind operation", err)
	if op == nil || op.Status != "committed" {
		t.Fatalf("operation = %+v, want still committed (within retention)", op)
	}
}

func TestResolveOneRewindOperationMarksDivergedWhenProjectRootMissing(t *testing.T) {
	rewinds, repository, _, sessionID, _ := newRewindControlFixture(t)
	owner, err := repository.People.HostOwner(t.Context())
	testutil.FailErr(t, "host owner", err)
	ctx := people.WithCaller(t.Context(), owner)

	op := sessionstore.RewindOperation{
		ID:              uuid.NewString(),
		SessionID:       sessionID,
		AnchorMessageID: "u-missing-root",
		InputDigest:     rewindInputDigest(sessionID, "u-missing-root"),
		ProjectDir:      "",
	}
	testutil.FailErr(t, "prepare rewind op", repository.Rewind.PrepareRewind(ctx, op))
	testutil.FailErr(t, "set applying", repository.Rewind.SetRewindPhase(ctx, op.ID, sessionstore.RewindApplying, ""))
	op.Status = sessionstore.RewindApplying

	if err := rewinds.resolveOneRewindOperation(ctx, op); err == nil {
		t.Fatal("resolveOneRewindOperation with empty ProjectDir succeeded, want error")
	}
	got, getErr := repository.Rewind.GetRewindOperation(ctx, op.ID)
	testutil.FailErr(t, "get rewind op", getErr)
	if got == nil || got.Status != sessionstore.RewindDiverged {
		t.Fatalf("status after missing project root = %+v, want %q", got, sessionstore.RewindDiverged)
	}
}

func TestResolveOneRewindOperationMarksDivergedWhenRollbackRefusesHumanBytes(t *testing.T) {
	mgr, journal, path := prepareJournalFixture(t)
	_, err := journal.Apply()
	testutil.FailErr(t, "apply journal", err)
	// Keep journal phase at applying so recovery takes the rollback path, which refuses diverged human bytes.
	journal.Phase = sessioncheckpoint.PhaseApplying
	testutil.FailErr(t, "write applying journal", journal.Write())
	testutil.FailErr(t, "human edit after apply", os.WriteFile(path, []byte("human work"), 0o644))

	op := sessionstore.RewindOperation{
		ID:              journal.ID,
		SessionID:       journal.TranscriptID,
		AnchorMessageID: journal.AnchorMessageID,
		InputDigest:     rewindInputDigest(journal.TranscriptID, journal.AnchorMessageID),
		ProjectDir:      journal.ProjectDir,
	}
	testutil.FailErr(t, "prepare rewind op", mgr.rewindStore.PrepareRewind(t.Context(), op))
	testutil.FailErr(t, "set applying", mgr.rewindStore.SetRewindPhase(t.Context(), op.ID, sessionstore.RewindApplying, ""))
	op.Status = sessionstore.RewindApplying

	if err := mgr.resolveOneRewindOperation(t.Context(), op); err == nil {
		t.Fatal("resolveOneRewindOperation succeeded despite diverged human bytes")
	}
	got, err := mgr.rewindStore.GetRewindOperation(t.Context(), op.ID)
	testutil.FailErr(t, "get rewind op", err)
	if got == nil || got.Status != sessionstore.RewindDiverged {
		t.Fatalf("status after rollback refusal = %+v, want %q", got, sessionstore.RewindDiverged)
	}
}

func newRewindControlFixture(t *testing.T) (*Rewinds, *sessionstore.Repositories, *sourceledger.Store, string, string) {
	t.Helper()
	database := testdbfixture.Open(t, "session.db")
	dir := t.TempDir()
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, dir)
	repository := sessionstore.NewSQL(database)
	projects := project.NewSQLRegistry(database)
	workspace := sessionscope.New(repository.Sessions)
	workspace.SetProjects(projects)
	captures := NewCapture(t.TempDir(), repository.Sessions, repository.Checkpoints, workspace)
	ledger := sourceledger.New(database, filepath.Join(captures.dataDir, "source-content"), sourceledger.Timing{})
	mutations := projectsource.NewSourceMutationService(database, ledger)
	rewinds := NewRewinds(repository.Sessions, repository.Transcript, repository.Rewind, captures, &promptstate.MutexRegistry{}, workspace, projects, &sourcerewind.Service{Planner: ledger.Comparisons, Mutations: mutations}, nil, Runtime{WorkersInFlight: func(context.Context, *api.Session) (int, bool) { return 0, false }})
	session, err := repository.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "bind workspace", repository.Sessions.UpdateSession(t.Context(), session.ID, func(s *api.Session) { s.WorkspacePath = dir }))
	return rewinds, repository, ledger, session.ID, dir
}
func controlPreviewDigest(t *testing.T, r *Rewinds, ctx context.Context, id, anchor string) string {
	t.Helper()
	preview, err := r.PreviewRewind(ctx, id, anchor)
	testutil.FailErr(t, "preview rewind", err)
	if len(preview.Issues) > 0 {
		t.Fatalf("preview issues: %+v", preview.Issues)
	}
	return preview.PlanDigest
}

func TestRewindPreviewDigestRejectedForEarlierMessageLeavingStateUnchanged(t *testing.T) {
	rewinds, repository, ledger, sessionID, dir := newRewindControlFixture(t)
	owner, err := repository.People.HostOwner(t.Context())
	testutil.FailErr(t, "host owner", err)
	ctx := people.WithCaller(t.Context(), owner)

	msg1 := api.Message{
		ID: "u-earlier", Role: api.MessageRoleUser, Content: "first edit",
		Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser,
		TrustTier: api.ContentTrustTierTrusted,
	}
	msg2 := api.Message{
		ID: "u-later", Role: api.MessageRoleUser, Content: "second edit",
		Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser,
		TrustTier: api.ContentTrustTierTrusted,
	}
	path := filepath.Join(dir, "file.txt")
	testutil.FailErr(t, "seed v0", os.WriteFile(path, []byte("v0"), 0o640))

	proj, err := rewinds.rewindProject(ctx, sessionID)
	testutil.FailErr(t, "resolve project", err)
	cpStore := sessioncheckpoint.New(rewinds.captures.dataDir, dir, repository.Checkpoints)

	// Turn 1: u-earlier edits file.txt v0 -> v1.
	testutil.FailErr(t, "append msg1", repository.Transcript.AppendMessages(ctx, sessionID, msg1))
	_, err = cpStore.Open(t.Context(), sessionID, msg1.ID)
	testutil.FailErr(t, "open cp1", err)
	testutil.FailErr(t, "capture cp1", cpStore.CapturePreImage(t.Context(), sessionID, msg1.ID, "file.txt", ""))
	testutil.FailErr(t, "write v1", os.WriteFile(path, []byte("v1"), 0o640))
	turn1, err := repository.Transcript.ReadSourceTurn(ctx, sessionID, 0)
	testutil.FailErr(t, "turn1", err)
	testutil.FailErr(t, "record turn1", ledger.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: proj.Roots[0].ID, Path: "file.txt"},
		ProjectID:      proj.ID, Op: api.SourceChangeOpWrite, Origin: api.SourceChangeOriginAgent,
		SessionID: sessionID, Turn: turn1.Number, Before: []byte("v0"), After: []byte("v1"),
	}))

	// Turn 2: u-later edits file.txt v1 -> v2.
	testutil.FailErr(t, "append msg2", repository.Transcript.AppendMessages(ctx, sessionID, msg2))
	_, err = cpStore.Open(t.Context(), sessionID, msg2.ID)
	testutil.FailErr(t, "open cp2", err)
	testutil.FailErr(t, "capture cp2", cpStore.CapturePreImage(t.Context(), sessionID, msg2.ID, "file.txt", ""))
	testutil.FailErr(t, "write v2", os.WriteFile(path, []byte("v2"), 0o640))
	turn2, err := repository.Transcript.ReadSourceTurn(ctx, sessionID, 0)
	testutil.FailErr(t, "turn2", err)
	testutil.FailErr(t, "record turn2", ledger.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: proj.Roots[0].ID, Path: "file.txt"},
		ProjectID:      proj.ID, Op: api.SourceChangeOpWrite, Origin: api.SourceChangeOriginAgent,
		SessionID: sessionID, Turn: turn2.Number, Before: []byte("v1"), After: []byte("v2"),
	}))

	// Preview rewinding to u-later, then attempt to apply that digest to u-earlier.
	preview, err := rewinds.PreviewRewind(ctx, sessionID, msg2.ID)
	testutil.FailErr(t, "preview u-later", err)
	if preview.PlanDigest == "" {
		t.Fatal("expected non-empty PlanDigest for u-later preview")
	}

	_, err = rewinds.RewindToPrompt(ctx, uuid.NewString(), sessionID, msg1.ID, preview.PlanDigest)
	if !errors.Is(err, ErrRewindPlanChanged) {
		t.Fatalf("RewindToPrompt with later-message digest err = %v, want ErrRewindPlanChanged", err)
	}

	// Nothing changed: file still holds v2 and both messages remain in the transcript.
	gotBytes, readErr := os.ReadFile(path)
	testutil.FailErr(t, "read file.txt", readErr)
	if string(gotBytes) != "v2" {
		t.Fatalf("file.txt = %q, want v2 unchanged", gotBytes)
	}
	msgsAfter, err := repository.Transcript.GetMessages(ctx, sessionID)
	testutil.FailErr(t, "get messages after refused rewind", err)
	if len(msgsAfter) != 2 {
		t.Fatalf("transcript messages = %d, want 2 unchanged", len(msgsAfter))
	}
}
