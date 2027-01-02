package native

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/pkg/api"
)

// stubAuthorship answers authorship without a store, so staging can be tested
// against a fixed ledger answer.
type stubAuthorship struct {
	paths []string
	err   error
}

func (s stubAuthorship) Record(context.Context, sourceledger.RecordInput) error { return nil }

func (s stubAuthorship) Prepare(context.Context, []sourceledger.RecordInput) (sourceledger.PreparedRecording, error) {
	return nativefixture.PreparedCapture(func(context.Context, *sql.Tx) (sourceledger.TrackedFile, error) {
		return sourceledger.TrackedFile{}, nil
	}), nil
}

func (s stubAuthorship) SessionAuthoredPaths(_ context.Context, _, _, _ string) ([]string, error) {
	return s.paths, s.err
}

// changedPathsGit reports a fixed dirty tree; every other manager method is
// unreachable from staging resolution.
type changedPathsGit struct {
	git.GitManager
	changed []string
}

func (g changedPathsGit) ChangedPaths(context.Context, string) ([]string, error) {
	return g.changed, nil
}

func stagingCtx(paths []string) tools.ToolContext {
	return tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "p1",
			SessionID: "s1"},
		Source: tools.InvocationSource{ActiveRootID: "r1",
			History: tools.SourceHistory{Authorship: stubAuthorship{paths: paths}}},
	}
}

// A dirty tree carries other writers' work. The default scope is this session's
// own writes; everything else is reported as left behind, not committed.
func TestCommitStagingDefaultsToSessionAuthorship(t *testing.T) {
	gm := changedPathsGit{changed: []string{"mine.go", "peer.go", "user-notes.md"}}
	staging, err := sessionCommitStaging(
		context.Background(), gm, stagingCtx([]string{"mine.go"}), "/repo", nil)
	if err != nil {
		t.Fatalf("sessionCommitStaging: %v", err)
	}
	if len(staging.Paths) != 1 || staging.Paths[0] != "mine.go" {
		t.Fatalf("staged = %v, want only mine.go", staging.Paths)
	}
	if staging.ExcludedCount != 2 {
		t.Fatalf("ExcludedCount = %d, want 2", staging.ExcludedCount)
	}
	for _, p := range staging.Excluded {
		if p == "mine.go" {
			t.Fatal("a staged path must not also report as uncommitted")
		}
	}
}

// Authored-but-clean paths were already committed in this session, so they add
// no no-op entries to the staged list.
func TestCommitStagingDropsAuthoredPathsWithoutChanges(t *testing.T) {
	gm := changedPathsGit{changed: []string{"second.go"}}
	staging, err := sessionCommitStaging(
		context.Background(), gm,
		stagingCtx([]string{"first.go", "second.go"}), "/repo", nil)
	if err != nil {
		t.Fatalf("sessionCommitStaging: %v", err)
	}
	if len(staging.Paths) != 1 || staging.Paths[0] != "second.go" {
		t.Fatalf("staged = %v, want only second.go", staging.Paths)
	}
}

// Unattributed dirty files require explicit path selection.
func TestCommitStagingRejectsWithoutSessionAuthorship(t *testing.T) {
	gm := changedPathsGit{changed: []string{"peer.go"}}
	_, err := sessionCommitStaging(
		context.Background(), gm, stagingCtx(nil), "/repo", nil)
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) {
		t.Fatalf("err = %v, want a structured reject", err)
	}
	if reject.Code != policycode.GitCommitNoSessionAuthorship {
		t.Fatalf("Code = %q, want GIT_COMMIT_NO_SESSION_AUTHORSHIP", reject.Code)
	}
}

// A ledger that cannot answer authorship is not permission to stage everything.
func TestCommitStagingRejectsWhenLedgerCannotAnswer(t *testing.T) {
	gm := changedPathsGit{changed: []string{"peer.go"}}
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "p1",
			SessionID: "s1"},
		Source: tools.InvocationSource{ActiveRootID: "r1"},
	}
	_, err := sessionCommitStaging(context.Background(), gm, tctx, "/repo", nil)
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.GitCommitNoSessionAuthorship {
		t.Fatalf("nil reader err = %v, want GIT_COMMIT_NO_SESSION_AUTHORSHIP", err)
	}

	// A real reader error must propagate rather than being dropped or staging paths.
	ledgerErr := errors.New("ledger database unavailable")
	tctx.Source.History.Authorship = stubAuthorship{paths: []string{"peer.go"}, err: ledgerErr}
	if _, err := sessionCommitStaging(context.Background(), gm, tctx, "/repo", nil); !errors.Is(err, ledgerErr) {
		t.Fatalf("reader error = %v, want %v", err, ledgerErr)
	}
}

type realLedgerAuthorship struct {
	store *sourceledger.Store
}

func (r realLedgerAuthorship) Record(ctx context.Context, in sourceledger.RecordInput) error {
	return r.store.Record(ctx, in)
}

func (r realLedgerAuthorship) Prepare(ctx context.Context, inputs []sourceledger.RecordInput) (sourceledger.PreparedRecording, error) {
	return r.store.Prepare(ctx, inputs)
}

func (r realLedgerAuthorship) SessionAuthoredPaths(ctx context.Context, projectID, sessionID, rootID string) ([]string, error) {
	return r.store.Walk.SessionAuthoredPaths(ctx, projectID, sessionID, rootID)
}

func TestCommitStagingPreservesLeadingSpacePathFromRealLedger(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "staging-space.db")
	testdbseed.InsertProject(t, sqlDB, "p1")
	_, err := sqlDB.ExecContext(ctx, `INSERT INTO project_roots (id, project_id, path, label, is_primary, added_at, kind)
		VALUES ('r1', 'p1', '/repo', 'repo', 1, ?, 'attached')`, timelayout.Format(time.Now().UTC()))
	testutil.FailErr(t, "insert root", err)

	store := sourceledger.New(sqlDB, t.TempDir(), sourceledger.Timing{})
	testutil.FailErr(t, "record leading-space file", store.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: " z"},
		ProjectID:      "p1",
		SessionID:      "s1",
		Turn:           1,
		Op:             api.SourceChangeOpCreate,
		Origin:         api.SourceChangeOriginAgent,
		OperationID:    "op-space",
		After:          []byte("spaced\n"),
	}))

	gm := changedPathsGit{changed: []string{" z", "z"}}
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "p1", SessionID: "s1"},
		Source: tools.InvocationSource{
			ActiveRootID: "r1",
			History:      tools.SourceHistory{Authorship: realLedgerAuthorship{store: store}},
		},
	}

	staging, err := sessionCommitStaging(ctx, gm, tctx, "/repo", nil)
	testutil.FailErr(t, "sessionCommitStaging", err)
	if len(staging.Paths) != 1 || staging.Paths[0] != " z" {
		t.Fatalf("staged paths = %q, want [\" z\"]", staging.Paths)
	}
	if staging.ExcludedCount != 1 || len(staging.Excluded) != 1 || staging.Excluded[0] != "z" {
		t.Fatalf("excluded = %q (count %d), want [\"z\"]", staging.Excluded, staging.ExcludedCount)
	}
}

// Paths the session staged itself join its authorship; unrelated changes stay out.
func TestCommitStagingIncludesSessionStagedPaths(t *testing.T) {
	gm := changedPathsGit{changed: []string{"generated.go", "peer.go"}}
	staging, err := sessionCommitStaging(context.Background(), gm, stagingCtx(nil), "/repo", []string{"generated.go"})
	if err != nil {
		t.Fatalf("sessionCommitStaging: %v", err)
	}
	if len(staging.Paths) != 1 || staging.Paths[0] != "generated.go" || staging.ExcludedCount != 1 {
		t.Fatalf("staging = %+v, want generated.go with peer.go excluded", staging)
	}
}
