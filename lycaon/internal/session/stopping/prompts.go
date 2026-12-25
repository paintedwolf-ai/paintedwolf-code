package stopping

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/submissionstate"
	"github.com/lycaon/lycaon/internal/usernotice"
	"github.com/lycaon/lycaon/pkg/api"
)

// Transcript keeps the text of a prompt that a stop cancels.
type Transcript interface {
	PreserveStoppedPrompt(ctx context.Context, sessionID, messageID string, inputs []promptinput.Input, notice *api.Message) error
}

// PromptNotRestoredCode is the notice of a canceled prompt whose text is lost.
const PromptNotRestoredCode = "PROMPT_NOT_RESTORED"

// NoticeCodes lists every notice a stop leaves in the chat.
func NoticeCodes() []string { return []string{PromptNotRestoredCode} }

// SetNotices binds the copy of the notices and refuses a catalog without them.
func (m *Service) SetNotices(catalog *usernotice.Catalog) error {
	rendered, ok := catalog.Render(PromptNotRestoredCode, nil)
	if !ok {
		return fmt.Errorf("stop notice %s has no visible user notice", PromptNotRestoredCode)
	}
	m.promptNotRestored = rendered.Message
	return nil
}

// stoppedPrompts are the prompts that still wait after a stop, all of them
// drafts, and those that the stop took back from a turn, which hold the draft.
type stoppedPrompts struct {
	drafts   []store.PromptSubmission
	returned []string
}

// settlePrompts closes the prompts of a stopped session, so that each one's text
// stands either in the chat or in the draft. A prompt whose turn had not opened
// counts as still waiting. After an error the open prompts stay open, for the
// next stop or start to settle with their text.
func (m *Service) settlePrompts(ctx context.Context, sessionID string, keepDrafts bool) (stoppedPrompts, error) {
	kept, err := m.settleWaiting(ctx, sessionID, keepDrafts)
	switch {
	case err != nil || submissionstate.AsksForStop(ctx, sessionID):
		return kept, err
	case keepDrafts:
		return kept, m.submissionStore.InterruptRunningPromptSubmissionsBySession(ctx, sessionID)
	default:
		return kept, m.submissionStore.InterruptPromptSubmissionsBySession(ctx, sessionID)
	}
}

func (m *Service) settleWaiting(ctx context.Context, sessionID string, keepDrafts bool) (stoppedPrompts, error) {
	var kept stoppedPrompts
	asked := submissionstate.AsksForStop(ctx, sessionID)
	var err error
	if kept.returned, err = m.submissionStore.ReturnStoppedPromptSubmissions(ctx, sessionID, func(inputJSON string) bool {
		return keepDrafts && promptinput.JournalRidesQueue(inputJSON)
	}); err != nil {
		return kept, err
	}
	waiting, err := m.submissionStore.ListQueuedUserPromptSubmissions(ctx, sessionID)
	if err != nil {
		return kept, err
	}
	var canceled []store.PromptSubmission
	var errs []error
	for i := range waiting {
		draft, draftErr := m.drafts.WaitsAsDraft(ctx, &waiting[i])
		switch {
		case draftErr != nil:
			errs = append(errs, draftErr)
		case keepDrafts && draft:
			kept.drafts = append(kept.drafts, waiting[i])
		case asked:
			// Sent behind the prompt that asks for the stop, it is the next request.
		default:
			canceled = append(canceled, waiting[i])
			kept.returned = slices.DeleteFunc(kept.returned, func(id string) bool { return id == waiting[i].ID })
		}
	}
	if err := errors.Join(append(errs, m.keepText(ctx, sessionID, canceled))...); err != nil {
		return kept, err
	}
	ids := make([]string, len(canceled))
	for i := range canceled {
		ids[i] = canceled[i].ID
	}
	return kept, m.submissionStore.CancelQueuedPromptSubmissions(ctx, ids)
}

// keepText stores the prompts in the chat, those of one interrupted turn as the
// one message they were sent as, and says there which text it cannot restore.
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
		var notice *api.Message
		for _, id := range turn {
			at := slices.IndexFunc(prompts, func(row store.PromptSubmission) bool { return row.ID == id })
			if at < 0 {
				continue
			}
			var in promptinput.Input
			if err := in.ReadJournal(prompts[at].InputJSON); err != nil {
				slog.ErrorContext(ctx, "the input of a stopped prompt is unreadable, so its text is not in the chat",
					"session_id", sessionID, "submission_id", id, "error", err)
				notice = &api.Message{
					Role: api.MessageRoleSystem, Origin: api.MessageOriginHost,
					Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
					Kind: api.MessageKindPromptNotRestored, HostSignalID: PromptNotRestoredCode,
					Visibility: api.MessageVisibilityTranscript, Content: m.promptNotRestored,
				}
				continue
			}
			in.SubmissionID, in.AuthorPersonID = id, prompts[at].SubmittedBy
			inputs = append(inputs, in)
		}
		if err := m.transcript.PreserveStoppedPrompt(ctx, sessionID, turn[0], inputs, notice); err != nil {
			return fmt.Errorf("keep the text of a stopped prompt: %w", err)
		}
	}
	return nil
}

// settleDraft shows the prompts that still wait, or empties the draft.
func (m *Service) settleDraft(ctx context.Context, sessionID string, keep bool, waiting stoppedPrompts) error {
	if m.queue == nil {
		return nil
	}
	if !keep {
		m.drafts.Publish(ctx, sessionID, m.queue.CancelAll(sessionID).Revision)
		return nil
	}
	for i := range waiting.drafts {
		row := &waiting.drafts[i]
		var in promptinput.Input
		if in.ReadJournal(row.InputJSON) != nil {
			continue
		}
		m.queue.AppendOrdered(sessionID, row.ID, row.SubmittedBy, strings.TrimSpace(in.Text), row.AdmissionSeq, row.CreatedAt, nil)
	}
	return m.drafts.TakeBack(ctx, sessionID, waiting.returned)
}
