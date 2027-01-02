package app

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

// presenceDrafts compares the result promotion would land with the text the person sees.
type presenceDrafts struct {
	readTask  func(context.Context, string) (*api.WorkerTask, bool, error)
	projects  *project.SQLRegistry
	documents *editordoc.Service
	// binding reads the worktree of the chat a session belongs to.
	binding func(ctx context.Context, sessionID string) (project.Binding, bool, error)
}

// checkout resolves the project in the checkout a session's chat works in.
func (d presenceDrafts) checkout(ctx context.Context, projectID, sessionID string) (*project.Project, error) {
	if d.projects == nil {
		return nil, errors.New("worker draft project unavailable")
	}
	p, err := d.projects.Get(ctx, projectID)
	if err != nil || d.binding == nil || strings.TrimSpace(sessionID) == "" {
		return p, err
	}
	binding, bound, err := d.binding(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if !bound {
		return p, nil
	}
	return project.WithWorktree(p, binding), nil
}

func (d presenceDrafts) RootBranch(ctx context.Context, chat agentpresence.ChatRef, rootID string) (string, error) {
	p, err := d.checkout(ctx, chat.ProjectID, chat.SessionID)
	if err != nil {
		return "", err
	}
	return string(p.BranchForRoot(rootID)), nil
}

func (d presenceDrafts) ReadyFiles(ctx context.Context, jobID string) ([]agentpresence.DraftFile, error) {
	if d.readTask == nil {
		return nil, errors.New("worker task reader unavailable")
	}
	task, ok, err := d.readTask(ctx, jobID)
	if err != nil || !ok {
		return nil, err
	}
	if task == nil {
		return nil, errors.New("worker draft project unavailable")
	}
	p, err := d.checkout(ctx, task.ProjectID, task.ParentSessionID)
	if err != nil {
		return nil, err
	}
	roots := project.RootRefsFrom(p)
	promote, err := worker.OpenPromoteResult(ctx, task, roots)
	if err != nil {
		return nil, err
	}
	changes, err := promote.Changes(ctx)
	if err != nil {
		return nil, err
	}
	files := make([]agentpresence.DraftFile, 0, len(changes.Entries))
	for _, changed := range changes.Entries {
		// Changed paths are baseline spellings; parse them once into their
		// structured identity against the session folder instead of
		// re-resolving display strings against the task-active root.
		root, rel, ok := projectroot.ParseBaselinePath(roots, changed.Path)
		if !ok || rel == "" || rel == "." {
			continue
		}
		file := agentpresence.DraftFile{Target: agentpresence.Target{RootID: root.ID, Path: rel}}
		if d.changedLines(ctx, p, promote, root.ID, rel, &file) {
			files = append(files, file)
		}
	}
	return files, nil
}

// changedLines fills a file's changed lines when both sides are text. A
// deleted, binary, or unreadable file leaves the draft whole-file. It reports
// false for a branch file whose bytes still match the primary file, which
// promotion would not change.
func (d presenceDrafts) changedLines(ctx context.Context, p *project.Project, promote *worker.PromoteResult, rootID, scopeRel string, file *agentpresence.DraftFile) bool {
	primaryBytes, branchBytes, branchPresent, err := promote.ReadPairBytesAt(ctx, rootID, scopeRel)
	if err == nil && branchPresent && primaryBytes != nil && bytes.Equal(primaryBytes, branchBytes) {
		return false
	}
	if err != nil || !branchPresent || !utf8.Valid(branchBytes) || !utf8.Valid(primaryBytes) {
		return true
	}
	before := string(primaryBytes)
	text, open, err := d.documents.PathText(ctx, p, file.RootID, file.Path)
	if err != nil {
		return true
	}
	if open {
		before = text
	}
	changes, err := documentcore.ChangedLines(before, strings.ReplaceAll(string(branchBytes), "\r\n", "\n"))
	if err != nil {
		return true
	}
	insertions, deletions := 0, 0
	for _, change := range changes {
		insertions += change.Added
		deletions += change.Removed
		span := agentpresence.Span{StartLine: change.StartLine, EndLine: change.EndLine}
		if change.Insertion {
			zero := 0
			span.StartCharacter, span.EndCharacter = &zero, &zero
		}
		file.Spans = append(file.Spans, span)
	}
	file.Insertions, file.Deletions = &insertions, &deletions
	return true
}
