package store

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerseed/workerport"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	workerRunA = "11111111-1111-4111-8111-111111111111"
	workerRunB = "22222222-2222-4222-8222-222222222222"
)

func TestWorkerJobTranscriptPagination(t *testing.T) {
	database := testdbfixture.Open(t, "worker-transcript.core.db.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	store := NewSQL(database)
	parent, err := store.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent chat", err)
	workers := workerport.Workers(t)
	round := api.WorkerTask{ID: workerRunA, ParentSessionID: parent.ID, AgentType: "repo-researcher", Prompt: "fixture", Brief: "fixture"}
	workerID, _ := workers.Send(t, database, round)
	session := workers.OpenChat(t, database, workerRunA)
	workers.Reach(t, database, workers.Claim(t, database, workerRunA), api.WorkerStatusComplete)
	round.ID, round.ChildSessionID = workerRunB, session.ID
	workers.SendNext(t, database, workerID, round)
	workers.Reach(t, database, workers.Claim(t, database, workerRunB), api.WorkerStatusComplete)
	assertWorkerJobTranscriptPagination(t, store, session.ID)
}

func assertWorkerJobTranscriptPagination(t *testing.T, store *Repositories, sessionID string) {
	t.Helper()
	if _, err := store.Transcript.GetWorkerJobMessages(t.Context(), sessionID, ""); err == nil {
		t.Fatal("empty worker job id was accepted")
	}
	for index, jobID := range []string{workerRunA, workerRunB, workerRunA, workerRunB, workerRunA} {
		err := store.Transcript.AppendMessages(t.Context(), sessionID, api.Message{
			ID:       string(rune('a' + index)),
			Role:     api.MessageRoleAssistant,
			Content:  jobID,
			WorkerID: jobID,
		})
		testutil.FailErr(t, "append worker message", err)
	}
	all, err := store.Transcript.GetWorkerJobMessages(t.Context(), sessionID, workerRunA)
	testutil.FailErr(t, "load worker transcript", err)
	if len(all) == 0 {
		t.Fatal("worker transcript is empty")
	}
	// Opening the worker's chat wrote its first message.
	opening := all[0].ID
	if got := messageIDs(all); !slices.Equal(got, []string{opening, "a", "c", "e"}) {
		t.Fatalf("worker transcript ids = %v", got)
	}

	tail, err := store.Transcript.GetTranscriptPage(t.Context(), sessionID, api.TranscriptPageQuery{
		Limit: 2, WorkerID: workerRunA,
	})
	testutil.FailErr(t, "load worker tail", err)
	if got := messageIDs(tail.Messages); len(got) != 2 || got[0] != "c" || got[1] != "e" {
		t.Fatalf("tail ids = %v", got)
	}
	if tail.OrdBounds == nil || tail.OrdBounds.FirstOrd != all[0].Ord || tail.OrdBounds.LastOrd != all[3].Ord {
		t.Fatalf("tail ord_bounds = %+v, want {%d %d}", tail.OrdBounds, all[0].Ord, all[3].Ord)
	}
	if tail.BeforeCursor == "" || tail.AfterCursor != "" {
		t.Fatalf("tail cursors = before:%v after:%v", tail.BeforeCursor, tail.AfterCursor)
	}

	before := tail.Messages[0].Ord
	older, err := store.Transcript.GetTranscriptPage(t.Context(), sessionID, api.TranscriptPageQuery{
		Before: &before, Limit: 2, WorkerID: workerRunA,
	})
	testutil.FailErr(t, "load older worker page", err)
	if got := messageIDs(older.Messages); !slices.Equal(got, []string{opening, "a"}) {
		t.Fatalf("older ids = %v", got)
	}
	if older.OrdBounds == nil || *older.OrdBounds != *tail.OrdBounds {
		t.Fatalf("older ord_bounds = %+v, want %+v", older.OrdBounds, tail.OrdBounds)
	}
	if older.BeforeCursor != "" || older.AfterCursor == "" {
		t.Fatalf("older cursors = before:%v after:%v", older.BeforeCursor, older.AfterCursor)
	}
}

func messageIDs(messages []api.Message) []string {
	ids := make([]string, len(messages))
	for index, message := range messages {
		ids[index] = message.ID
	}
	return ids
}
