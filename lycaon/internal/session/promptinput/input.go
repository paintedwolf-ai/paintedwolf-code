package promptinput

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/pkg/api"
)

// HostSignal is the machine identity persisted on a host turn receipt.
type HostSignal struct {
	Kind              api.MessageKind `json:"kind"`
	ID                string          `json:"id"`
	TranscriptVisible bool            `json:"transcript_visible,omitempty"`
	AuthorPersonID    string          `json:"author_person_id,omitempty"`
}

// Input is one user-facing or host-authored turn.
type Input struct {
	// TurnKind says who opened the turn; Validate keeps the payloads consistent with it.
	TurnKind               turnkind.Kind `json:"turn_kind"`
	RecoveryContinuationID string        `json:"recovery_continuation_id,omitempty"`
	// ModeIntent applies only when the user submission is admitted.
	ModeIntent    *api.SessionMode   `json:"-"`
	SourceContext *api.SourceContext `json:"source_context,omitempty"`
	SubmissionID  string             `json:"submission_id,omitempty"`
	// SubmissionIDs binds coalesced receipts to one execution turn.
	SubmissionIDs []string `json:"-"`
	// AuthorPersonID is the sender recorded on the admission receipt.
	AuthorPersonID string `json:"-"`
	// WorkerJobID binds retry attempts to one semantic worker turn.
	WorkerJobID string `json:"worker_job_id,omitempty"`
	// WorkerAssignment marks the text as the coordinator's instruction for a
	// worker round.
	WorkerAssignment bool                     `json:"worker_assignment,omitempty"`
	Text             string                   `json:"text"`
	ArtifactIDs      []string                 `json:"artifact_ids,omitempty"`
	ContentParts     []api.MessageContentPart `json:"content_parts,omitempty"`
	// ToolProfile overrides the session tool profile for this turn.
	ToolProfile string `json:"tool_profile,omitempty"`
	// WritePinRootID and WritePinGlobs constrain writes under one root.
	WritePinRootID string      `json:"write_pin_root_id,omitempty"`
	WritePinGlobs  []string    `json:"write_pin_globs,omitempty"`
	HostSignal     *HostSignal `json:"host_signal,omitempty"`
	// ProseFinish closes the whole run.
	ProseFinish bool `json:"prose_finish,omitempty"`
	// Continuation delivers explicit user direction inside the open visible turn.
	Continuation bool                `json:"continuation,omitempty"`
	Recovery     *api.PromptRecovery `json:"recovery,omitempty"`
}

// ReadJournal restores the input for replay or asks for re-entry on a new device.
func (in *Input) ReadJournal(data string) error {
	if data == store.RecoveryReentryJSON {
		return store.ErrRecoveryInputUnavailable
	}
	return decodeJournal(data, in)
}

// SubmissionMessageID is the persisted admission identity shared by coalesced inputs.
func (in Input) SubmissionMessageID() string {
	if id := strings.TrimSpace(in.SubmissionID); id != "" {
		return id
	}
	if len(in.SubmissionIDs) > 0 {
		return strings.TrimSpace(in.SubmissionIDs[0])
	}
	return ""
}

func (in Input) HostSignalID() string {
	if in.HostSignal == nil {
		return ""
	}
	return strings.TrimSpace(in.HostSignal.ID)
}

func (in Input) UserInstruction() string {
	if len(in.ContentParts) == 0 {
		return strings.TrimSpace(in.Text)
	}
	return strings.TrimSpace(api.MessageUserInstructionContent(api.Message{
		Role: api.MessageRoleUser, Content: in.Text,
		Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, TrustTier: api.ContentTrustTierTrusted,
		ContentParts: in.ContentParts,
	}))
}

func Coalesce(inputs []Input) Input {
	texts := make([]string, 0, len(inputs))
	submissionIDs := make([]string, 0, len(inputs))
	continuation := false
	author := ""
	for _, in := range inputs {
		if author == "" {
			author = in.AuthorPersonID
		}
		if t := strings.TrimSpace(in.Text); t != "" {
			texts = append(texts, t)
		}
		if id := strings.TrimSpace(in.SubmissionID); id != "" {
			submissionIDs = append(submissionIDs, id)
		}
		continuation = continuation || in.Continuation
	}
	return Input{
		TurnKind: turnkind.User,
		Text:     strings.Join(texts, "\n\n"), SubmissionIDs: submissionIDs,
		Continuation: continuation, AuthorPersonID: author,
	}
}

// draftFields are the Input fields a text-only submission may carry and still
// ride the next-turn draft; any other field the input sets keeps it off.
var draftFields = api.DeclareFields[Input](api.FieldSet{
	"TurnKind":       "user turns ride the draft; non-user turns are excluded before field inspection",
	"Text":           "the draft itself",
	"SubmissionID":   "the receipt the draft settles",
	"SubmissionIDs":  "the receipts the draft settles",
	"AuthorPersonID": "read from the receipt row",
	"WorkerJobID":    "binds retries of one worker turn",
	"ModeIntent":     "applies only when the submission is admitted",
	"Continuation":   "coalesced drafts keep it",
	"SourceContext":  "a view without locations is ambient; locations are checked first",
})

// JournalRidesQueue reports whether a stored input can ride the next-turn
// draft. One that cannot be read has no text to edit there.
func JournalRidesQueue(data string) bool {
	var in Input
	return in.ReadJournal(data) == nil && in.RidesQueue()
}

// RidesQueue reports a text-only input that can ride the next-turn draft.
func (in Input) RidesQueue() bool {
	if strings.TrimSpace(in.Text) == "" || !in.IsUserTurn() || in.SourceContext != nil && len(in.SourceContext.Locations) > 0 {
		return false
	}
	v := reflect.ValueOf(in)
	for i := range v.NumField() {
		if !draftFields.Has(v.Type().Field(i).Name) && !v.Field(i).IsZero() {
			return false
		}
	}
	return true
}

// ClearQueuedContinuation drops the in-memory send-into-running-turn mark when
// startup recovery returns a user prompt to the queue, leaving non-user turns
// and device-bound reentry sentinels intact. Unreadable stored input returns an
// error instead of being treated as having nothing to clear.
func ClearQueuedContinuation(data string) (string, bool, error) {
	var in Input
	if err := in.ReadJournal(data); err != nil {
		if errors.Is(err, store.ErrRecoveryInputUnavailable) {
			return data, false, nil
		}
		return "", false, fmt.Errorf("read queued prompt input: %w", err)
	}
	if !in.Continuation || !in.IsUserTurn() {
		return data, false, nil
	}
	in.Continuation = false
	encoded, err := json.Marshal(in)
	if err != nil {
		return "", false, fmt.Errorf("encode recovered prompt input: %w", err)
	}
	return string(encoded), true, nil
}

// FromSubmission rejects fields the text draft cannot preserve.
func FromSubmission(row *store.PromptSubmission) (Input, error) {
	var in Input
	if err := in.ReadJournal(row.InputJSON); err != nil {
		return Input{}, fmt.Errorf("stored prompt input is invalid: %w", err)
	}
	if !in.RidesQueue() {
		return Input{}, fmt.Errorf("stored prompt input cannot ride the next-turn draft")
	}
	in.AuthorPersonID = row.SubmittedBy
	return in, nil
}
