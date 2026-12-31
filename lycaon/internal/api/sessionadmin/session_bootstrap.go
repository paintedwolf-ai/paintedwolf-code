package sessionadmin

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workerresults"
	"github.com/lycaon/lycaon/internal/worker"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *Bootstrap) HandleSessionBootstrap(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	// The hub is optional; without one there is no cursor to resume from.
	eventCursor := ""
	if s.Events != nil {
		eventCursor = s.Events.CurrentCursor()
	}
	sess, err := s.SessionStore.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrSessionNotFound) {
			s.responses.Fail(w, wire.ApiErrorCodeSessionNotFound, "chat not found")
			return
		}
		s.responses.InternalError(w, r, err)
		return
	}
	if err := s.SessionView.EnrichSession(r.Context(), sess); err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	transcript, err := s.Sessions.Runner.Transcript.GetTranscriptPage(r.Context(), id, wire.TranscriptPageQuery{})
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	if transcript.Messages == nil {
		transcript.Messages = []wire.Message{}
	}
	root := sess.RootSessionID
	var progressSnapshot progress.Snapshot
	if s.ProgressStore != nil {
		if progressSnapshot, err = s.ProgressStore.Snapshot(r.Context(), root); err != nil {
			s.responses.InternalError(w, r, err)
			return
		}
	}
	progressDigest := progress.BuildDigest(progressSnapshot)
	rows, err := s.Sessions.Workers.Notes.ListFindings(r.Context(), root, findings.DefaultListCap)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	findingsDigest := findings.BuildDigestFromRows(rows)
	queue := s.Sessions.Chats.Drafts.Snapshot(id)
	coordinator, err := s.Sessions.Coordinator.Context.RunContext(r.Context(), id)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	clock, err := s.Sessions.Runner.Clocks.Read(r.Context(), root)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	workers, checkpoints, err := s.sessionBootstrapWorkersAndCheckpoints(
		r.Context(), sess.ProjectID, id,
	)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	background := s.sessionBackgroundOutputs(r.Context(), id)
	previews := []wire.PreviewAttachment{}
	if s.Preview != nil {
		previews = s.Preview.SnapshotForSession(r.Context(), id)
		if previews == nil {
			previews = []wire.PreviewAttachment{}
		}
	}
	outcomes := s.Sessions.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(id)
	activeLLMCall, activeLLMCallSeq, activeLLMCallEpoch := s.EventPublisher.SessionLLMCallSnapshot(id)
	httpio.WriteJSON(w, http.StatusOK, wire.SessionBootstrap{
		EventCursor:        eventCursor,
		ContinuationNotice: outcomes.Notices.Snapshot(),
		Continuations:      outcomes.Actions.Snapshot(),
		Activities:         s.EventPublisher.SessionActivities(id),
		ActiveLLMCall:      activeLLMCall,
		ActiveLLMCallSeq:   activeLLMCallSeq,
		ActiveLLMCallEpoch: activeLLMCallEpoch,
		Session:            *sess, Transcript: transcript,
		Progress: progressDigest, TurnClock: clock, Findings: findingsDigest, Queue: queue,
		Coordinator: coordinator, Workers: workers, Checkpoints: checkpoints,
		BackgroundOutputs: background, Previews: previews,
	})
}

func (s *Bootstrap) sessionBootstrapWorkersAndCheckpoints(
	ctx context.Context,
	projectID string,
	sessionID string,
) ([]wire.WorkerTask, []wire.CheckpointEvent, error) {
	workers := []wire.WorkerTask{}
	if s.Tasks != nil {
		cursor := ""
		for {
			page, err := s.Tasks.ListSessionPage(ctx, worker.SessionPageQuery{
				ProjectID: projectID,
				SessionID: sessionID,
				Cursor:    cursor,
				Limit:     worker.MaxSessionPageSize,
			})
			if err != nil {
				return nil, nil, err
			}
			workers = append(workers, workerresults.PublicTasks(page.Workers)...)
			if page.NextCursor == "" {
				break
			}
			cursor = page.NextCursor
		}
	}
	if s.Checkpoints == nil {
		return workers, []wire.CheckpointEvent{}, nil
	}
	checkpoints, err := s.Checkpoints.ListPendingForParent(ctx, sessionID, nil)
	if err != nil {
		return nil, nil, err
	}
	return workers, checkpoints, nil
}

func (s *Bootstrap) sessionBackgroundOutputs(ctx context.Context, sessionID string) []wire.BackgroundProcessOutput {
	processes := s.Sessions.Processes.ListBackgroundProcesses(ctx, sessionID)
	out := make([]wire.BackgroundProcessOutput, 0, len(processes))
	for _, process := range processes {
		if process.Output != nil {
			out = append(out, *process.Output)
		}
	}
	return out
}
