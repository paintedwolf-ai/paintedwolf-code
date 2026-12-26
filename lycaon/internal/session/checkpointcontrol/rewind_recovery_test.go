package checkpointcontrol

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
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

	rootID := sessiontree.RootID(ctx, repository.Sessions, sessionID)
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

	testutil.FailErr(t, "sweep committed rewinds", rewinds.sweepSettledRewinds(ctx))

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
	journal.Source.Phase = sourcerewind.PhaseRollingBack
	testutil.FailErr(t, "stop during rollback", journal.Write())
	testutil.FailErr(t, "human edit after apply", os.WriteFile(path, []byte("human work"), 0o644))

	op := sessionstore.RewindOperation{
		ID:              journal.ID,
		SessionID:       journal.TranscriptID,
		AnchorMessageID: journal.AnchorMessageID,
		InputDigest:     rewindInputDigest(journal.TranscriptID, journal.AnchorMessageID),
		ProjectDir:      journal.ProjectDir,
	}
	testutil.FailErr(t, "prepare rewind op", mgr.rewindStore.PrepareRewind(t.Context(), op))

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
	return newRewindControlFixtureIn(t, t.TempDir())
}

func newRewindControlFixtureIn(t *testing.T, dir string) (*Rewinds, *sessionstore.Repositories, *sourceledger.Store, string, string) {
	t.Helper()
	root := rewindFixtureProject(dir)
	testutil.FailErr(t, "create project", os.Mkdir(root, 0o700))
	rewinds, repository, ledger, database := openRewindControlFixture(t, dir)
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, root)
	session, err := repository.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "bind workspace", repository.Sessions.UpdateSession(t.Context(), session.ID, func(s *api.Session) { s.WorkspacePath = root }))
	return rewinds, repository, ledger, session.ID, root
}

func rewindFixtureProject(dir string) string { return filepath.Join(dir, "project") }

func openRewindControlFixture(t *testing.T, dir string) (*Rewinds, *sessionstore.Repositories, *sourceledger.Store, *db.Store) {
	t.Helper()
	database := testdbfixture.OpenPath(t, filepath.Join(dir, "session.db"))
	repository := sessionstore.NewSQL(database)
	projects := project.NewSQLRegistry(database)
	workspace := sessionscope.New(repository.Sessions)
	workspace.SetProjects(projects)
	captures := NewCapture(filepath.Join(dir, "state"), repository.Sessions, repository.Checkpoints, workspace)
	ledger := sourceledger.New(database, filepath.Join(captures.dataDir, "source-content"), sourceledger.Timing{})
	mutations := projectsource.NewSourceMutationService(database, ledger)
	rewinds := NewRewinds(repository.Sessions, repository.Transcript, repository.Rewind, captures, &promptstate.MutexRegistry{}, workspace, projects, &sourcerewind.Service{Planner: ledger.Comparisons, Mutations: mutations}, nil, Runtime{WorkersInFlight: func(context.Context, *api.Session) int { return 0 }})
	return rewinds, repository, ledger, database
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
