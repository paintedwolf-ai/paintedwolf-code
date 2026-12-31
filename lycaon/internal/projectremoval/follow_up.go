package projectremoval

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/lycaon/lycaon/internal/projectroot"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// FollowUp is what a removal still owes once its folder or project is gone. It
// is recorded before that, with everything that can no longer be read after it.
// Every member is stored, so that none can go missing unnoticed.
type FollowUp struct {
	// Due is set once the subject is gone and the outcome is recorded.
	Due bool `json:"due"`
	// Cleaned is set once what the app kept of the folders is gone.
	Cleaned bool `json:"cleaned"`
	// Paths are the removed folders, whose checkpoints go with them.
	Paths []string `json:"paths"`
	// Label names a removed folder to the chats of its project.
	Label string `json:"label"`
	// WorkEnded is set when workers or their changes ended with the folder.
	WorkEnded bool `json:"work_ended"`
	// Folders are those of the project before the removal.
	Folders []Folder `json:"folders"`
	// Chats are the ones still to tell. The project keeps them when it loses a folder.
	Chats []ChatNotice `json:"chats"`
}

// Folder is a project folder as the record keeps it.
type Folder struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Variable string `json:"variable"`
	Path     string `json:"path"`
	Primary  bool   `json:"primary"`
}

// ChatNotice names the ended work of one chat. It is empty for a chat that lost none.
type ChatNotice struct {
	ChatID string `json:"chat_id"`
	// RootID is the chat's folder before the removal.
	RootID  string        `json:"root_id"`
	Workers []EndedWorker `json:"workers"`
	Changes []EndedChange `json:"changes"`
}

// EndedWorker is a worker that the removal stopped.
type EndedWorker struct {
	Name      string `json:"name"`
	AgentType string `json:"agent_type"`
}

// EndedChange is a worker's change that the removal gave up.
type EndedChange struct {
	Worker string `json:"worker"`
	// MergedFiles names what an interrupted merge changed and could not restore.
	MergedFiles []string `json:"merged_files"`
}

// FoldersOf keeps the folders that a project has now.
func FoldersOf(roots []projectroot.RootRef) []Folder {
	folders := make([]Folder, 0, len(roots))
	for _, root := range roots {
		folders = append(folders, Folder{ID: root.ID, Label: root.Label, Variable: root.Variable, Path: root.Path, Primary: root.IsPrimary})
	}
	return folders
}

// Roots returns the folders before the removal, as the rest of the host knows them.
func (f FollowUp) Roots() []projectroot.RootRef {
	roots := make([]projectroot.RootRef, 0, len(f.Folders))
	for _, folder := range f.Folders {
		roots = append(roots, projectroot.RootRef{ID: folder.ID, Label: folder.Label, Variable: folder.Variable, Path: folder.Path, IsPrimary: folder.Primary})
	}
	return roots
}

// conclude settles a record whose outcome is observed. One that owes a
// follow-up stays open, and so does one whose subject could not be read.
func (r *record) conclude() {
	switch {
	case r.FollowUp == nil:
	case removed(r.Result):
		r.FollowUp.Due = true
		if r.FollowUp.Cleaned && len(r.FollowUp.Chats) == 0 {
			r.FollowUp = nil
		}
	case r.Result.ProjectState != "unknown":
		r.FollowUp = nil
	}
	r.Settled = r.FollowUp == nil
}

// due reports whether the subject is gone and something is still owed.
func (r record) due() bool { return r.FollowUp != nil && r.FollowUp.Due }

// finish records the outcome and then does what the removal owes, while its
// project still admits no turn. What fails stays in the record.
func (o *Owner) finish(ctx context.Context, row record) (wire.ProjectRemovalResult, error) {
	row.conclude()
	// Receipts outlive runner cancellation: a run stopped by shutdown still records the observed state.
	if err := o.Store.save(context.WithoutCancel(ctx), row); err != nil || !row.due() {
		return row.Result, err
	}
	return row.Result, errors.Join(o.tell(ctx, row, row.FollowUp.Chats), o.cleanUp(ctx, row))
}

// tell writes in each of the chats what the removal did and takes them off the
// record. The caller makes sure that the chats are at rest. A chat that cannot be
// written keeps none of the others from it: its next turn writes it first, or
// else the next start.
func (o *Owner) tell(ctx context.Context, row record, chats []ChatNotice) error {
	told := map[string]bool{}
	for _, chat := range chats {
		if ctx.Err() != nil {
			// The host stops. The next start tells the others.
			break
		}
		if err := o.Tell(ctx, row.Result, *row.FollowUp, chat); err != nil {
			slog.WarnContext(ctx, "chat still has to hear of a removed folder", "project_id", row.ProjectID, "operation_id", row.Result.OperationID, "session_id", chat.ChatID, "err", err)
			continue
		}
		told[chat.ChatID] = true
	}
	if len(told) == 0 {
		return nil
	}
	return o.paid(ctx, row.Result.OperationID, func(owed *FollowUp) {
		owed.Chats = slices.DeleteFunc(owed.Chats, func(chat ChatNotice) bool { return told[chat.ChatID] })
	})
}

// cleanUp removes what the app kept of the folders. It needs no chat at rest.
func (o *Owner) cleanUp(ctx context.Context, row record) error {
	if row.FollowUp.Cleaned {
		return nil
	}
	if err := o.CleanUp(ctx, row.Result, row.FollowUp.Paths); err != nil {
		slog.WarnContext(ctx, "removal keeps its cleanup for the next start", "project_id", row.ProjectID, "operation_id", row.Result.OperationID, "err", err)
		return nil
	}
	return o.paid(ctx, row.Result.OperationID, func(owed *FollowUp) { owed.Cleaned = true })
}

// paid takes something off a due record. Turns of several chats and a start can
// do so at the same time, so it changes what is stored now.
func (o *Owner) paid(ctx context.Context, operationID string, change func(*FollowUp)) error {
	ctx = context.WithoutCancel(ctx)
	o.owedMu.Lock()
	defer o.owedMu.Unlock()
	row, found, err := o.Store.read(ctx, operationID)
	if err != nil || !found || !row.due() {
		return err
	}
	change(row.FollowUp)
	row.conclude()
	return o.Store.save(ctx, row)
}

// TellChat writes what removals still owe the chat. Call it when a turn of the
// chat opens, before anything else of the turn is written.
func (o *Owner) TellChat(ctx context.Context, projectID, chatID string) error {
	return o.eachOpenFolder(ctx, projectID, func(row record) error {
		at := slices.IndexFunc(row.FollowUp.Chats, func(chat ChatNotice) bool { return chat.ChatID == chatID })
		if at < 0 {
			return nil
		}
		return o.tell(ctx, row, row.FollowUp.Chats[at:at+1])
	})
}

// TellAll writes what removals still owe any chat, before a start lets projects
// run turns. hold keeps the turns of a project away until it is released; the
// chats of a project that already runs one hear of it at their next turn.
func (o *Owner) TellAll(ctx context.Context, hold func(projectID string) (func(), error)) error {
	return o.eachOpenFolder(ctx, "", func(row record) error {
		release, err := hold(row.ProjectID)
		if err != nil {
			slog.InfoContext(ctx, "chats hear of a removed folder at their next turn", "project_id", row.ProjectID, "operation_id", row.Result.OperationID, "reason", err)
			return nil
		}
		defer release()
		return o.tell(ctx, row, row.FollowUp.Chats)
	})
}

// eachOpenFolder settles what became of each open folder removal, in one project
// or in all, and does the work for those that owe something. One that fails
// keeps no other from it.
func (o *Owner) eachOpenFolder(ctx context.Context, projectID string, work func(record) error) error {
	return eachPage(ctx, func(after string) ([]string, error) { return o.Store.openFolders(ctx, projectID, after) }, func(id string) error {
		row, err := o.recoverOperation(ctx, id)
		if err != nil || !row.due() {
			return err
		}
		return work(row)
	})
}

// eachPage does the work for every operation that the pages name, until ctx ends.
func eachPage(ctx context.Context, page func(after string) ([]string, error), work func(id string) error) error {
	after := ""
	var failed []error
	for {
		ids, err := page(after)
		if err != nil || len(ids) == 0 {
			return errors.Join(append(failed, err)...)
		}
		for _, id := range ids {
			if err := ctx.Err(); err != nil {
				return errors.Join(append(failed, err)...)
			}
			if err := work(id); err != nil {
				failed = append(failed, fmt.Errorf("removal %s: %w", id, err))
			}
		}
		after = ids[len(ids)-1]
	}
}
