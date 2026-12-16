package watch_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestStandingAuthorshipAfterTurnRetention(t *testing.T) {
	for _, kind := range api.AllStandingWatchTargetKindValues() {
		t.Run(string(kind), func(t *testing.T) {
			h := newStandingHarness(t, time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC))
			ctx := t.Context()
			target := &watch.StandingTarget{Kind: kind}
			if kind == api.StandingWatchTargetKindExistingChat {
				target.SessionID = "chat-1"
			}
			ledger := sourceledger.New(h.db, t.TempDir(), sourceledger.Timing{})
			location := sourceledger.RecordLocation{RootID: h.rootID, Path: "watched.txt"}
			first := sourceledger.RecordInput{RecordLocation: location, ProjectID: h.projectID, Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginExternal, After: []byte("v1\n")}
			testutil.FailErr(t, "seed ledger", ledger.Record(ctx, first))
			sw, err := h.engine.Create(ctx, h.ownerID, watch.StandingWatchInput{ProjectID: h.projectID, Name: "Review", Prompt: "Review",
				Target: target, Conditions: []awaitstore.Condition{{Kind: "file_change", Root: "repo", Path: location.Path}}})
			testutil.FailErr(t, "create attributed watch", err)
			run, err := h.engine.RunNow(ctx, h.ownerID, h.projectID, sw.WatchID, sw.Revision)
			testutil.FailErr(t, "dispatch initial run", err)
			bindSourceCalls(t, h, run)
			testutil.FailErr(t, "settle initial run", h.engine.SettleRun(ctx, run.SessionID, watch.RunCompleted))
			_, err = h.db.ExecContext(ctx, `DELETE FROM turns WHERE session_id=?`, run.SessionID)
			testutil.FailErr(t, "expire retained turn", err)
			h.clock.Advance(20 * time.Minute)
			effect := sourceledger.RecordInput{RecordLocation: location, ProjectID: h.projectID, Op: api.SourceChangeOpWrite, Origin: api.SourceChangeOriginAgent, SessionID: run.SessionID, ToolCallID: "write", Cause: "agent_edit", Before: first.After}
			observe := func(after string, want int) {
				t.Helper()
				effect.After = []byte(after)
				testutil.FailErr(t, "persist source change", ledger.Record(ctx, effect))
				testutil.FailErr(t, "publish source change", os.WriteFile(filepath.Join(h.rootDir, location.Path), effect.After, 0o600))
				effect.Before = effect.After
				testutil.FailErr(t, "observe source effects", h.store.NotifyWorkspaceChange(ctx, h.projectID, h.rootDir))
				runs, _, err := h.engine.ListRuns(ctx, h.projectID, sw.WatchID, "", 10)
				testutil.FailErr(t, "load runs after publication", err)
				if len(runs) != want {
					t.Fatalf("%s/%s/%s: got %d runs, want %d", effect.Cause, effect.JobID, effect.ToolCallID, len(runs), want)
				}
				if runs[0].Status == watch.RunRunning {
					testutil.FailErr(t, "settle follow-up", h.engine.SettleRun(ctx, runs[0].SessionID, watch.RunCompleted))
				}
				h.clock.Advance(20 * time.Minute)
			}
			observe("v2\n", 1)
			effect.JobID, effect.Cause, effect.ToolCallID = "source-job", "overlay_promote", ""
			observe("v3\n", 1)
			effect.JobID, effect.Cause, effect.ToolCallID = "", "agent_edit", "different-turn"
			observe("v4\n", 2)
			effect.Origin, effect.PersonID, effect.Cause, effect.ToolCallID = api.SourceChangeOriginUser, h.ownerID, "user_save", ""
			observe("v5\n", 3)
			effect.Origin, effect.PersonID, effect.Cause, effect.ToolCallID = api.SourceChangeOriginAgent, "", "agent_edit", "write"
			mixedAuthorship(t, h, ledger, &effect)
			observe("v5\nab", 4)
		})
	}
}

func mixedAuthorship(t *testing.T, h *standingHarness, ledger *sourceledger.Store, effect *sourceledger.RecordInput) {
	t.Helper()
	ctx := t.Context()
	file, err := ledger.History.QueryAttribution(ctx, h.projectID, sourcebranch.Trunk, h.rootID, effect.Path)
	testutil.FailErr(t, "resolve shared file", err)
	tx, err := h.db.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin shared edits", err)
	defer func() { _ = tx.Rollback() }()
	for i, origin := range []api.SourceChangeOrigin{api.SourceChangeOriginAgent, api.SourceChangeOriginUser} {
		edit := sourceledger.TextContribution{ProjectID: h.projectID, FileID: file.FileID, DocumentID: "shared", Epoch: 1, Revision: int64(i + 2),
			OperationID: string(origin), Origin: origin, Inserted: []sourceledger.TextIdentityRange{{Client: uint32(i + 2), End: 1}}, CreatedAt: h.clock.Now()}
		if i == 0 {
			edit.SessionID, edit.ToolCallID = effect.SessionID, effect.ToolCallID
		} else {
			edit.PersonID = h.ownerID
		}
		testutil.FailErr(t, "record shared author", sourceledger.RecordTextContributionTx(ctx, tx, edit))
	}
	testutil.FailErr(t, "publish shared authors", tx.Commit())
	effect.TextBefore = &sourceledger.TextState{DocumentID: "shared", Epoch: 1, Revision: 1, Spans: []sourceledger.TextSpan{{Client: 1, Length: 3}}}
	effect.TextAfter = &sourceledger.TextState{DocumentID: "shared", Epoch: 1, Revision: 3, Spans: []sourceledger.TextSpan{{Client: 1, Length: 3}, {Client: 2, Index: 3, Length: 1}, {Client: 3, Index: 4, Length: 1}}}
}
