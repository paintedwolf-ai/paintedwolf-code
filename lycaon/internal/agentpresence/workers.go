package agentpresence

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// Drafts reads a completed worker job's pending changes to primary files.
type Drafts interface {
	// ReadyFiles returns each changed file with its changed lines in the current primary text.
	ReadyFiles(ctx context.Context, jobID string) ([]DraftFile, error)
	// RootBranch names the checkout of a root that the chat's workers land in.
	RootBranch(ctx context.Context, chat ChatRef, rootID string) (string, error)
}

// SetDrafts installs the worker draft reader once workers exist.
func (t *Tracker) SetDrafts(drafts Drafts) {
	t.enqueue(func() { t.drafts = drafts })
}

// WorkerReserved records paths a worker session reserved before drafting them.
func (t *Tracker) WorkerReserved(ctx context.Context, sessionID string, targets []Target) {
	if t == nil || len(targets) == 0 {
		return
	}
	ctx = context.WithoutCancel(ctx)
	t.enqueue(func() {
		ref, ok := t.chat(ctx, sessionID)
		if !ok || ref.JobID == "" {
			return
		}
		files := make([]DraftFile, len(targets))
		for i, target := range targets {
			files[i] = DraftFile{Target: target}
		}
		t.workerDrafts(ctx, ref.SessionID, ref.JobID, api.AgentWorkerDraftStateReserved, files)
	})
}

// WorkerReleased drops reservations a worker session released; no targets releases them all.
func (t *Tracker) WorkerReleased(ctx context.Context, sessionID string, targets []Target) {
	if t == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	t.enqueue(func() {
		ref, ok := t.chat(ctx, sessionID)
		if !ok || ref.JobID == "" {
			return
		}
		t.mutate(ctx, ref, func(c *chatPresence) bool {
			before := len(c.drafts)
			c.drafts = slices.DeleteFunc(c.drafts, func(d api.AgentWorkerDraft) bool {
				if d.WorkerID != ref.JobID || d.State != api.AgentWorkerDraftStateReserved {
					return false
				}
				// A reservation names no checkout: the draft's was filled in when it was recorded.
				return len(targets) == 0 || slices.ContainsFunc(targets, func(target Target) bool {
					return target.RootID == d.RootID && target.Path == d.Path
				})
			})
			return len(c.drafts) != before
		})
	})
}

// ObserveDelivered follows worker drafts from committed worker and source events.
func (t *Tracker) ObserveDelivered(ctx context.Context, topic api.EventTopic, data json.RawMessage) error {
	if t == nil {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	if topic == api.EventTopicWorker {
		var ev api.WorkerEvent
		if err := json.Unmarshal(data, &ev); err != nil {
			return err
		}
		t.enqueue(func() { t.workerEvent(ctx, ev) })
		return nil
	}
	if topic == api.EventTopicSourceChanged {
		var ev api.SourceChangesEvent
		if err := json.Unmarshal(data, &ev); err != nil {
			return err
		}
		if ev.WorkspaceKind == api.SourceWorkspaceKindWorker {
			t.enqueue(func() { t.workerSourceChanges(ctx, ev) })
		}
	}
	return nil
}

func (t *Tracker) workerEvent(ctx context.Context, ev api.WorkerEvent) {
	chat := strings.TrimSpace(ev.ParentSessionID)
	job := strings.TrimSpace(ev.WorkerID)
	if chat == "" || job == "" {
		return
	}
	switch ev.MergeStatus {
	case api.WorkerMergeStatusPending:
		if ev.Status == api.WorkerStatusComplete {
			t.completeDrafts(ctx, chat, job)
		}
	case api.WorkerMergeStatusApplying, api.WorkerMergeStatusRebasing:
		t.workerLanding(ctx, chat, job)
	case api.WorkerMergeStatusMerged, api.WorkerMergeStatusRejected, api.WorkerMergeStatusAborted, api.WorkerMergeStatusOrphaned:
		t.workerSettled(ctx, chat, job)
	case "":
		if ev.Status.IsUnsuccessful() {
			t.workerSettled(ctx, chat, job)
		}
	default:
		return
	}
}

func (t *Tracker) workerSourceChanges(ctx context.Context, ev api.SourceChangesEvent) {
	type jobKey struct{ session, job string }
	byJob := map[jobKey][]DraftFile{}
	var order []jobKey
	for _, change := range ev.Changes {
		if change.WorkerID == "" || change.SessionID == "" || change.Op == api.SourceChangeOpDelete && change.IsDir != nil && *change.IsDir {
			continue
		}
		key := jobKey{session: change.SessionID, job: change.WorkerID}
		if _, seen := byJob[key]; !seen {
			order = append(order, key)
		}
		byJob[key] = append(byJob[key], DraftFile{Target: Target{RootID: change.RootID, Path: change.Path}})
	}
	for _, key := range order {
		ref, ok := t.chat(ctx, key.session)
		if !ok {
			continue
		}
		t.workerDrafts(ctx, ref.SessionID, key.job, api.AgentWorkerDraftStateDrafting, byJob[key])
	}
}

// ReadyJob is a completed worker job whose promotion has not landed.
type ReadyJob struct {
	// ChatSessionID is the session that dispatched the job.
	ChatSessionID string
	JobID         string
}

// RestoreReadyDrafts publishes drafts for jobs that completed before the host
// started. Presence lives in memory, but a pending promotion outlives it.
func (t *Tracker) RestoreReadyDrafts(ctx context.Context, jobs []ReadyJob) {
	if t == nil || len(jobs) == 0 {
		return
	}
	ctx = context.WithoutCancel(ctx)
	t.enqueue(func() {
		for _, job := range jobs {
			t.completeDrafts(ctx, job.ChatSessionID, job.JobID)
		}
	})
}

func (t *Tracker) completeDrafts(ctx context.Context, chat, job string) {
	if t.drafts != nil {
		if files, err := t.drafts.ReadyFiles(ctx, job); err == nil {
			t.workerReady(ctx, chat, job, files)
			return
		}
	}
	// Completion is known even when the changed files and their line marks are not.
	ref, ok := t.chat(ctx, chat)
	if !ok || job == "" {
		return
	}
	t.mutate(ctx, ref, func(c *chatPresence) bool {
		changed := false
		for i, draft := range c.drafts {
			if draft.WorkerID == job {
				c.drafts[i] = api.AgentWorkerDraft{
					WorkerID: job, RootID: draft.RootID, Path: draft.Path, BranchID: draft.BranchID,
					State: api.AgentWorkerDraftStateReady, Extent: api.AgentPresenceExtentWholeFile,
					Ranges:     []api.AgentTextRange{},
					DocumentID: "", Epoch: 0, Insertions: nil, Deletions: nil,
				}
				changed = true
			}
		}
		return changed
	})
}
