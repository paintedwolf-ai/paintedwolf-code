package processcontrol

import (
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
)

func TestWatchIntegrationRecordsCommandSettlements(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	database := testdbfixture.Open(t, "process_watch.db")
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)

	f := &completionFixture{waiting: true}
	service := New(database, f, f, f, f)
	service.SetLoop(f, f)
	clock := testutil.NewFakeClock(now)
	ws := watch.NewStore(database, clock, watch.ProjectRootAuthority(database))
	service.SetWatches(ws)

	if _, ok, err := service.ProcessCompletion(t.Context(), "session", "missing"); ok || err != nil {
		t.Fatal("expected missing handle to report false")
	}

	owner := watch.Owner{Kind: watch.OwnerSession, ProjectID: testdbseed.DefaultProjectID, SessionID: "session"}
	cmdWatch, err := ws.Register(t.Context(), watch.RegisterRequest{
		Owner:        owner,
		InvocationID: "inv-cmd-1",
		Conditions:   []awaitstore.Condition{{Kind: "process_done", Handles: []string{"handle"}}},
		ExpiresAt:    now.Add(10 * time.Minute),
	})
	testutil.FailErr(t, "register command watch", err)

	service.HandleCommandCompletion(t.Context(), bgprocess.Completion{
		SessionID:  "session",
		Handle:     "handle",
		Attempt:    startRun(t, service, "handle"),
		OriginTool: "command",
		ExitCode:   1,
		FinishedAt: now,
		Tail:       "exit 1",
	})

	fact, ok, err := service.ProcessCompletion(t.Context(), "session", "handle")
	testutil.FailErr(t, "read durable process completion", err)
	if !ok || fact.Handle != "handle" {
		t.Fatalf("ProcessCompletion = (%+v, %v), want handle", fact, ok)
	}
	snap, err := ws.Inspect(t.Context(), owner, cmdWatch.Handle)
	testutil.FailErr(t, "inspect command watch", err)
	if snap.LatestMatch == nil || snap.LatestMatch.Outcome != "failed" {
		t.Fatalf("expected failed command watch match, got %+v", snap.LatestMatch)
	}
}
