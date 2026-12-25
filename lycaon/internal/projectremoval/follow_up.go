package projectremoval

import (
	"context"
	"log/slog"

	wire "github.com/lycaon/lycaon/pkg/api"
)

// FollowUp is what a removal still owes once its folder or project is gone. It
// is recorded before that, with everything that can no longer be read after it.
type FollowUp struct {
	// Due is set once the subject is gone and the outcome is recorded.
	Due bool `json:"due,omitempty"`
	// Paths are the removed folders, whose checkpoints go with them.
	Paths []string `json:"paths,omitempty"`
	// Label names a removed folder to the chats of its project.
	Label string `json:"label,omitempty"`
	// Chats are the ones to tell about the work that ended.
	Chats []ChatNotice `json:"chats,omitempty"`
}

// ChatNotice names the ended work of one chat. It is empty for a chat that lost none.
type ChatNotice struct {
	ChatID  string        `json:"chat_id"`
	Workers []EndedWorker `json:"workers,omitempty"`
	Changes []EndedChange `json:"changes,omitempty"`
}

// EndedWorker is a worker that the removal stopped.
type EndedWorker struct {
	Name      string `json:"name,omitempty"`
	AgentType string `json:"agent_type,omitempty"`
}

// EndedChange is a worker's change that the removal gave up.
type EndedChange struct {
	Worker string `json:"worker,omitempty"`
	// MergedFiles names what an interrupted merge changed and could not restore.
	MergedFiles []string `json:"merged_files,omitempty"`
}

// conclude settles a record whose outcome is observed. One that owes a
// follow-up stays open, and so does one whose subject could not be read.
func (r *record) conclude() {
	switch {
	case r.FollowUp == nil:
	case removed(r.Result):
		r.FollowUp.Due = true
	case r.Result.ProjectState != "unknown":
		r.FollowUp = nil
	}
	r.Settled = r.FollowUp == nil
}

// finish records the outcome and then does what the removal owes. A step that
// fails leaves the record open, and the next start does the follow-up again.
func (o *Owner) finish(ctx context.Context, row record) (wire.ProjectRemovalResult, error) {
	// Receipts outlive runner cancellation: a run stopped by shutdown still records the observed state.
	receiptCtx := context.WithoutCancel(ctx)
	row.conclude()
	if err := o.Store.save(receiptCtx, row); err != nil || row.Settled || !row.FollowUp.Due {
		return row.Result, err
	}
	if err := o.FollowUp(ctx, row.Result, *row.FollowUp); err != nil {
		slog.WarnContext(ctx, "removal keeps its follow-up for the next start", "project_id", row.ProjectID, "operation_id", row.Result.OperationID, "err", err)
		return row.Result, nil
	}
	row.FollowUp, row.Settled = nil, true
	return row.Result, o.Store.save(receiptCtx, row)
}
