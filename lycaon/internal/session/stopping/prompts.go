package stopping

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/submissionstate"
)

// Transcript keeps the text of a prompt that a stop cancels.
type Transcript interface {
	PreserveAcceptedPrompt(ctx context.Context, sessionID string, in promptinput.Input) error
}

// stoppedPrompts are the prompts that still wait after a stop, all of them
// drafts, and those among them that the stop took back from a turn.
type stoppedPrompts struct {
	drafts   []store.PromptSubmission
	returned []string
}

// settlePrompts closes the prompts of a stopped session, so that each one's text
// stands either in the chat or in the draft. A prompt whose turn had not opened
// counts as still waiting.
func (m *Service) settlePrompts(ctx context.Context, sessionID string, keepDrafts bool) (stoppedPrompts, error) {
	kept, err := m.settleWaiting(ctx, sessionID, keepDrafts)
	switch {
	case submissionstate.AsksForStop(ctx, sessionID):
		return kept, err
	case keepDrafts || err != nil:
		return kept, errors.Join(err, m.submissionStore.InterruptRunningPromptSubmissionsBySession(ctx, sessionID))
	default:
		return kept, m.submissionStore.InterruptPromptSubmissionsBySession(ctx, sessionID)
	}
}

func (m *Service) settleWaiting(ctx context.Context, sessionID string, keepDrafts bool) (stoppedPrompts, error) {
	var kept stoppedPrompts
	returned, err := m.submissionStore.ReturnUnopenedPromptSubmissions(ctx, sessionID, func(inputJSON string) bool {
		return keepDrafts && promptinput.JournalRidesQueue(inputJSON)
	})
	if err != nil {
		return kept, err
	}
	waiting, err := m.submissionStore.ListQueuedUserPromptSubmissions(ctx, sessionID)
	if err != nil {
		return kept, err
	}
	kept.returned = returned
	var canceled []store.PromptSubmission
	for i := range waiting {
		draft, draftErr := m.drafts.WaitsAsDraft(ctx, &waiting[i])
		if draftErr != nil {
			return kept, draftErr
		}
		if keepDrafts && draft {
			kept.drafts = append(kept.drafts, waiting[i])
		} else {
			canceled = append(canceled, waiting[i])
		}
	}
	if err := m.keepText(ctx, sessionID, canceled); err != nil {
		return kept, err
	}
	ids := make([]string, len(canceled))
	for i := range canceled {
		ids[i] = canceled[i].ID
	}
	return kept, m.submissionStore.CancelQueuedPromptSubmissions(ctx, ids)
}

// keepText stores the prompts in the chat, those of one interrupted turn as the
// one message they were sent as.
func (m *Service) keepText(ctx context.Context, sessionID string, prompts []store.PromptSubmission) error {
	var kept []string
	for i := range prompts {
		if slices.Contains(kept, prompts[i].ID) {
			continue
		}
		turn, err := m.submissionStore.OpenedReceipts(ctx, sessionID, prompts[i].ID)
		if err != nil {
			return err
		}
		if len(turn) == 0 {
			turn = []string{prompts[i].ID}
		}
		kept = append(kept, turn...)
		var inputs []promptinput.Input
		for j := range prompts {
			var in promptinput.Input
			if !slices.Contains(turn, prompts[j].ID) || in.ReadJournal(prompts[j].InputJSON) != nil {
				continue
			}
			in.SubmissionID, in.AuthorPersonID = prompts[j].ID, prompts[j].SubmittedBy
			inputs = append(inputs, in)
		}
		if len(inputs) == 0 {
			continue
		}
		in := inputs[0]
		if len(inputs) > 1 {
			in = promptinput.Coalesce(inputs)
		}
		if strings.TrimSpace(in.Text) == "" && len(in.ContentParts) == 0 && len(in.ArtifactIDs) == 0 {
			continue
		}
		if err := m.transcript.PreserveAcceptedPrompt(ctx, sessionID, in); err != nil {
			return fmt.Errorf("keep the text of a stopped prompt: %w", err)
		}
	}
	return nil
}

// settleDraft shows the prompts that still wait, or empties the draft.
func (m *Service) settleDraft(ctx context.Context, sessionID string, keep bool, waiting stoppedPrompts) {
	if m.queue == nil {
		return
	}
	if !keep {
		m.drafts.Publish(ctx, sessionID, m.queue.CancelAll(sessionID).Revision)
		return
	}
	for i := range waiting.drafts {
		row := &waiting.drafts[i]
		var in promptinput.Input
		if in.ReadJournal(row.InputJSON) != nil {
			continue
		}
		m.queue.AppendOrdered(sessionID, row.ID, row.SubmittedBy, strings.TrimSpace(in.Text), row.AdmissionSeq, row.CreatedAt, nil)
	}
	m.drafts.Publish(ctx, sessionID, m.queue.ReturnTurn(sessionID, waiting.returned).Revision)
}
