package command_test

import (
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPublishedNoChangeWindowSurvivesSettlementAndRestart(t *testing.T) {
	gate := make(chan time.Time)
	var done sync.Once
	release := func() { done.Do(func() { close(gate) }) }
	defer release()
	f := newWindowFixture(t, sourceledger.Timing{After: func(time.Duration) <-chan time.Time { return gate }})
	out := &tools.ToolInvocationOut{}
	var callID string
	configure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		callID = tc.Identity.ToolCallID
		tc.Effects.Out = out
	}
	f.continuousCoverage.Store(true)
	repochangetest.Watch(t, f.Dir)
	t.Cleanup(func() { repochange.CloseRoot(f.Dir) })
	result := f.run(t, `external -- /bin/sh -c 'true'`)
	if result.Status != 0 || result.SourceWindow == nil || len(out.CardFacts) == 0 {
		t.Fatalf("no-change command result = %+v, facts = %+v", result, out.CardFacts)
	}
	window := result.SourceWindow.ID
	if len(out.CardFacts[0].SourceWindows) != 1 || out.CardFacts[0].SourceWindows[0] != window {
		t.Fatalf("unsettled result facts = %+v", out.CardFacts)
	}
	// Publish after settlement to exercise the race between terminal pruning
	// and persistence of the pending result.
	release()
	testutil.AwaitClosed(t, "no-change window settles", f.opener.last.Load().Settled())
	ctx := t.Context()
	msg := api.Message{ID: "receipt", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
		Tool: "command", ToolCallID: callID, CardFacts: out.CardFacts,
	}}
	sessions := store.NewSQL(f.Database)
	testutil.FailErr(t, "publish command receipt", sessions.Transcript.AppendMessages(ctx, f.Session, msg))
	var path string
	testutil.FailErr(t, "locate database", f.Database.QueryRowContext(ctx, "SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&path))
	testutil.FailErr(t, "close database", f.Database.Close())
	reopened, err := db.Open(path)
	testutil.FailErr(t, "restart database", err)
	t.Cleanup(func() { testutil.FailErr(t, "close reopened database", reopened.Close()) })
	fresh := sourceledger.New(reopened, t.TempDir(), sourceledger.Timing{})
	testutil.FailErr(t, "recover settled windows", fresh.Commands.RecoverInterruptedWindows(ctx))
	chat := store.NewSQL(reopened)
	stored, err := chat.Transcript.GetMessage(ctx, f.Session, msg.ID)
	testutil.FailErr(t, "reopen receipt", err)
	ids := stored.ToolResult.CardFacts[0].SourceWindows
	windows, err := fresh.Commands.CommandWindows(ctx, ids)
	testutil.FailErr(t, "resolve stored observation", err)
	got, ok := windows[window]
	if !ok || got.State != api.SourceCommandWindowEnded || len(got.Coverage) == 0 {
		t.Fatalf("reopened observation = %+v", got)
	}
	for _, folder := range got.Coverage {
		if folder.State != api.SourceWindowCoverageComplete {
			t.Fatalf("unexpected observation gap %+v", folder)
		}
	}
	var objects int
	testutil.FailErr(t, "count pinned objects", reopened.QueryRowContext(ctx, "SELECT count(*) FROM source_command_window_objects WHERE window_id = ?", window).Scan(&objects))
	if objects != 0 {
		t.Fatalf("pinned objects = %d", objects)
	}
	testutil.FailErr(t, "delete chat", chat.Sessions.Delete(ctx, f.Session))
	collected, err := db.New(reopened).DeleteUnreferencedEndedSourceCommandWindows(ctx)
	testutil.FailErr(t, "collect deleted chat observations", err)
	if collected != 1 {
		t.Fatalf("collected windows = %d, want 1", collected)
	}
}
