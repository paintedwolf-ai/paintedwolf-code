package agentpresence

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

type unreadableDrafts struct{}

func (unreadableDrafts) ReadyFiles(context.Context, string) ([]DraftFile, error) {
	return nil, errors.New("worker folder unavailable")
}

func (unreadableDrafts) RootBranch(context.Context, ChatRef, string) (string, error) {
	return "", nil
}

func TestCompletedWorkerKeepsKnownFilesWhenResultReadFails(t *testing.T) {
	for _, delivery := range []string{"event", "restore"} {
		t.Run(delivery, func(t *testing.T) {
			tracker, _, rec := newFixture()
			ctx := t.Context()
			jobs := []ReadyJob{{ChatSessionID: "chat", JobID: "job-1"}}
			count := 2
			tracker.SetDrafts(fakeDrafts{"job-1": {{
				Target: Target{RootID: "root", Path: "a.go"}, Insertions: &count, Deletions: &count, Spans: []Span{line(3, 4)},
			}}})
			tracker.RestoreReadyDrafts(ctx, jobs)
			deliver(t, tracker, api.EventTopicSourceChanged, api.SourceChangesEvent{
				ProjectID: project, WorkspaceKind: api.SourceWorkspaceKindWorker,
				Changes: []api.SourceChange{
					{RootID: "root", Path: "a.go", Op: api.SourceChangeOpWrite, SessionID: "worker", WorkerID: "job-1"},
					{RootID: "root", Path: "b.go", Op: api.SourceChangeOpWrite, SessionID: "worker", WorkerID: "job-1"},
					{RootID: "root", Path: "a.go", Op: api.SourceChangeOpWrite, SessionID: "chat", WorkerID: "job-2"},
				},
			})
			before := rec.last(t).Presence.WorkerDrafts
			if len(before) != 3 || before[0].State != api.AgentWorkerDraftStateDrafting || len(before[0].Ranges) == 0 {
				t.Fatalf("drafts before completion = %+v", before)
			}
			tracker.SetDrafts(unreadableDrafts{})
			if delivery == "event" {
				deliver(t, tracker, api.EventTopicWorker, api.WorkerEvent{
					WorkerID: "job-1", ParentSessionID: "chat", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending,
				})
			} else {
				tracker.RestoreReadyDrafts(ctx, jobs)
			}
			drafts := rec.last(t).Presence.WorkerDrafts
			if len(drafts) != 3 {
				t.Fatalf("drafts after completion = %+v", drafts)
			}
			for _, draft := range drafts {
				if draft.WorkerID == "job-2" {
					if draft.State != api.AgentWorkerDraftStateDrafting {
						t.Fatalf("other worker changed: %+v", draft)
					}
					continue
				}
				if draft.State != api.AgentWorkerDraftStateReady || draft.Extent != api.AgentPresenceExtentWholeFile || len(draft.Ranges) != 0 || draft.Insertions != nil || draft.Deletions != nil || draft.DocumentID != "" || draft.Epoch != 0 {
					t.Errorf("finished worker retained stale detail: %+v", draft)
				}
			}
		})
	}
}
