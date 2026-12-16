package events

import (
	"fmt"
	"testing"
	"time"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestActivitySnapshotsReplaceMissedEdges(t *testing.T) {
	for _, kind := range []api.ActivityKind{"running_tool", "awaiting_wake", "preparing_context"} {
		t.Run(string(kind), func(t *testing.T) {
			publisher := &Publisher{}
			lease := api.ActivityEvent{ActivityID: "lease", Kind: kind, Status: api.ActivityStatusActive, StartedAt: time.Now(), WaitTriggers: []string{"timer"}}
			publisher.PublishActivity(t.Context(), "project", "session", lease)
			publisher.PublishActivity(t.Context(), "project", "other", lease)
			lease.WaitTriggers[0] = "changed"
			snapshot := publisher.SessionActivities("session")
			if len(snapshot) != 1 || snapshot[0].WaitTriggers[0] != "timer" {
				t.Fatalf("active snapshot lost lease ownership: %+v", snapshot)
			}
			snapshot[0].WaitTriggers[0] = "mutated snapshot"
			if publisher.SessionActivities("session")[0].WaitTriggers[0] != "timer" {
				t.Fatal("snapshot mutation changed the publisher's active lease")
			}
			lease.Status = api.ActivityStatusDone
			publisher.PublishActivity(t.Context(), "project", "session", lease)
			publisher.PublishActivity(t.Context(), "project", "session", lease)
			if got := publisher.SessionActivities("session"); len(got) != 0 {
				t.Fatalf("settled lease survived: %+v", got)
			}
			if got := publisher.SessionActivities("other"); len(got) != 1 {
				t.Fatalf("settlement changed another session: %+v", got)
			}
			if got := (&Publisher{}).SessionActivities("other"); len(got) != 0 {
				t.Fatalf("new host inherited process-local work: %+v", got)
			}
		})
	}
}

type recordingActivityObserver struct {
	events []api.ActivityEvent
}

func (r *recordingActivityObserver) ObserveActivity(ev api.ActivityEvent) {
	r.events = append(r.events, ev)
}

func TestActivitySnapshotRejectsReorderedActiveAndStaleProgress(t *testing.T) {
	obs := &recordingActivityObserver{}
	publisher := &Publisher{ActivityObserver: obs}
	started := time.Now().UTC()

	first := api.ActivityEvent{
		ActivityID: "lease-cred-1",
		SessionID:  "sess-1",
		Kind:       api.ActivityKindIndexingCredentials,
		Status:     api.ActivityStatusActive,
		StartedAt:  started,
		Role:       api.ActivityCallRoleCoordinator,
		Indexing: &api.CredentialIndexingProgress{
			RootID:                        "r1",
			RootLabel:                     "repo",
			DirectoriesVisited:            25,
			CredentialFilesRead:           2,
			StepSequence:                  2,
			CumulativeDirectoriesVisited:  80,
			CumulativeCredentialFilesRead: 4,
		},
	}
	publisher.PublishActivity(t.Context(), "project", "sess-1", first)

	// Stale earlier step_sequence must be rejected.
	staleStep := first
	staleStep.Indexing = &api.CredentialIndexingProgress{
		RootID:                        "r1",
		RootLabel:                     "repo",
		DirectoriesVisited:            10,
		CredentialFilesRead:           1,
		StepSequence:                  1,
		CumulativeDirectoriesVisited:  10,
		CumulativeCredentialFilesRead: 1,
	}
	publisher.PublishActivity(t.Context(), "project", "sess-1", staleStep)
	if len(obs.events) != 1 {
		t.Fatalf("stale step should not publish; got %d events", len(obs.events))
	}

	// Next step with lower reported cumulative count preserves monotonic high-water mark.
	nextStep := first
	nextStep.Indexing = &api.CredentialIndexingProgress{
		RootID:                        "r1",
		RootLabel:                     "repo",
		DirectoriesVisited:            3,
		CredentialFilesRead:           0,
		StepSequence:                  3,
		CumulativeDirectoriesVisited:  50,
		CumulativeCredentialFilesRead: 2,
	}
	publisher.PublishActivity(t.Context(), "project", "sess-1", nextStep)
	snap := publisher.SessionActivities("sess-1")
	if len(snap) != 1 || snap[0].Indexing == nil {
		t.Fatalf("expected 1 active indexing lease, got %+v", snap)
	}
	if snap[0].Indexing.CumulativeDirectoriesVisited != 80 || snap[0].Indexing.CumulativeCredentialFilesRead != 4 {
		t.Fatalf("cumulative counters regressed: %+v", snap[0].Indexing)
	}
	// Mutating snapshot must not mutate stored Indexing.
	snap[0].Indexing.DirectoriesVisited = 999
	if publisher.SessionActivities("sess-1")[0].Indexing.DirectoriesVisited != 3 {
		t.Fatal("snapshot mutation altered stored Indexing")
	}

	// Terminal done edge closes lease; subsequent reordered active edge must not resurrect it.
	done := first
	done.Status = api.ActivityStatusDone
	publisher.PublishActivity(t.Context(), "project", "sess-1", done)
	publisher.PublishActivity(t.Context(), "project", "sess-1", first)
	if got := publisher.SessionActivities("sess-1"); len(got) != 0 {
		t.Fatalf("reordered active edge resurrected closed lease: %+v", got)
	}
}

func TestActivitySnapshotClosedHistoryRolloverAndDuplicateTerminal(t *testing.T) {
	publisher := &Publisher{}
	started := time.Now().UTC()
	closeLease := func(id string) api.ActivityEvent {
		ev := api.ActivityEvent{
			ActivityID: id,
			SessionID:  "sess-roll",
			Kind:       api.ActivityKindPreparingContext,
			Status:     api.ActivityStatusActive,
			StartedAt:  started,
		}
		publisher.PublishActivity(t.Context(), "project", "sess-roll", ev)
		done := ev
		done.Status = api.ActivityStatusDone
		publisher.PublishActivity(t.Context(), "project", "sess-roll", done)
		return ev
	}

	var lease256 api.ActivityEvent
	for i := 1; i <= maxClosedActivitiesPerSession; i++ {
		ev := closeLease(fmt.Sprintf("lease-%d", i))
		if i == maxClosedActivitiesPerSession {
			lease256 = ev
		}
	}

	// Duplicate terminal at capacity must NOT empty closed history.
	dupDone := lease256
	dupDone.Status = api.ActivityStatusDone
	publisher.PublishActivity(t.Context(), "project", "sess-roll", dupDone)
	publisher.PublishActivity(t.Context(), "project", "sess-roll", lease256)
	if got := publisher.SessionActivities("sess-roll"); len(got) != 0 {
		t.Fatalf("duplicate terminal at capacity permitted resurrection of lease-256: %+v", got)
	}

	// Closing lease 257 evicts only the oldest (lease-1), keeping lease-256 protected.
	closeLease("lease-257")
	publisher.PublishActivity(t.Context(), "project", "sess-roll", lease256)
	if got := publisher.SessionActivities("sess-roll"); len(got) != 0 {
		t.Fatalf("rollover at 257 permitted resurrection of recently closed lease-256: %+v", got)
	}

	// Teardown reclaims per-session tracker state cleanly.
	publisher.ClearSessionActivities("sess-roll")
	if _, exists := publisher.closedActivities["sess-roll"]; exists {
		t.Fatal("ClearSessionActivities did not reclaim closedActivities state")
	}
}
