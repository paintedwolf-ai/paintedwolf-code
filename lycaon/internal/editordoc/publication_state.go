package editordoc

import (
	"context"
	"errors"
	"io/fs"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/textfile"
)

// ErrFileUnread is no answer from the disk: the save stays pending, and the text
// in the draft, until the file can be read.
var ErrFileUnread = errors.New("the saved file cannot be read")

// UnreadFile names the file that gave no answer.
type UnreadFile struct {
	RootID, Path string
	Cause        error
}

func (e *UnreadFile) Error() string   { return ErrFileUnread.Error() + ": " + e.Cause.Error() }
func (e *UnreadFile) Unwrap() []error { return []error{ErrFileUnread, e.Cause} }

// publicationTarget is where one save lands, resolved once for the publication.
type publicationTarget struct {
	project      *project.Project
	root, parent string
	// replaced is the text the file held when it was last seen unchanged.
	replaced []byte
}

func (c savePublisher) publicationTarget(ctx context.Context, d *Document, m *Mutation) (*publicationTarget, error) {
	if d.Path != m.Path || d.RootID != m.RootID {
		return nil, projectsource.ErrSourceWriteConflict
	}
	p, err := c.s.projectBranch(ctx, m.ProjectID, m.BranchID)
	if err != nil {
		return nil, err
	}
	if err := checkWorkspace(p, d); err != nil {
		return nil, err
	}
	target := &publicationTarget{project: p, root: rootPath(p, m.RootID)}
	if target.root == "" {
		return nil, ErrRootDetached
	}
	target.parent, err = c.s.publicationParent(ctx, target.root, d)
	return target, err
}

// publishMutation lands the journaled bytes: an exclusive create when the
// document expected no file, a guarded replacement otherwise. A save that
// stopped after its write finds the bytes there and does not write again, so
// the journaled text before the change stays what the file held.
//
// It returns the state the save has reached, and the reason unless its bytes
// are in place. The save is still prepared when nothing is known about the file.
func (c savePublisher) publishMutation(ctx context.Context, d *Document, m *Mutation) (MutationStatus, error) {
	if c.s.beforePublish != nil {
		c.s.beforePublish(ctx, d, m)
	}
	target, err := c.publicationTarget(ctx, d, m)
	if err != nil {
		return stateWithoutBytes(m.RootID, m.Path, err)
	}
	state, err := target.state(m)
	if err != nil || state != MutationPrepared {
		return state, err
	}
	// The file can have held another text for a moment while the save was prepared.
	if !m.Creates() && textfile.SHA256(m.BeforeBytes) != m.ExpectedSHA256 {
		m.BeforeBytes, m.UpdatedAt = target.replaced, time.Now().UTC()
		err = c.s.store.UpdateMutation(ctx, m)
	}
	if err != nil {
		return MutationPrepared, err
	}
	writeErr := c.writeMutation(ctx, target, m)
	if writeErr == nil {
		return MutationFileApplied, nil
	}
	// The write can fail after its bytes are in place.
	state, err = target.state(m)
	switch {
	case state == MutationFileApplied:
		return state, nil
	case err != nil || ctx.Err() != nil:
		return state, errors.Join(writeErr, err)
	case errors.Is(writeErr, projectsource.ErrSourceWriteConflict):
		return MutationConflict, writeErr
	}
	return MutationFailed, writeErr
}

func (c savePublisher) writeMutation(ctx context.Context, target *publicationTarget, m *Mutation) error {
	p := documentProject(target.project, m.RootID)
	req := projectsource.SourceWriteRequest{Path: m.Path, RootID: m.RootID, Content: m.Content, Encoding: m.Encoding,
		BaseSHA256: m.ExpectedSHA256, OutsideParentIdentity: target.parent, AfterStage: c.s.afterWriteStage}
	var err error
	if m.Creates() {
		_, err = projectsource.ApplySourceWriteCreate(p, req)
	} else {
		_, err = projectsource.ApplySourceWriteCAS(ctx, p, req)
	}
	return err
}

// publicationState asks the disk what became of a save whose bytes are
// journaled. They are in place, or the file still holds the text they replace
// and the save is prepared. A file that is neither, a part of the bytes
// included, is a conflict; one that is gone fails the save. An error beside
// "prepared" is no answer.
func (c savePublisher) publicationState(ctx context.Context, d *Document, m *Mutation) (MutationStatus, error) {
	target, err := c.publicationTarget(ctx, d, m)
	if err != nil {
		return stateWithoutBytes(m.RootID, m.Path, err)
	}
	return target.state(m)
}

func (t *publicationTarget) state(m *Mutation) (MutationStatus, error) {
	raw, err := readPublicationPreimage(t.root, m.Path, t.parent)
	current := ""
	switch {
	case err == nil:
		current = textfile.SHA256(raw)
	case errors.Is(err, fs.ErrNotExist) && m.Creates():
	default:
		return stateWithoutBytes(m.RootID, m.Path, err)
	}
	switch current {
	case m.AfterSHA256:
		return MutationFileApplied, nil
	case m.ExpectedSHA256:
		t.replaced = raw
		return MutationPrepared, nil
	}
	return MutationConflict, projectsource.ErrSourceWriteConflict
}

// stateWithoutBytes separates an answer about the save's file from a look that
// failed. Only an answer ends the save; whatever is not known to be one leaves
// it prepared.
func stateWithoutBytes(rootID, path string, err error) (MutationStatus, error) {
	var failure syscall.Errno
	switch {
	case errors.Is(err, ErrFileUnread):
		return MutationPrepared, err
	case errors.Is(err, projectsource.ErrSourceWriteConflict):
		return MutationConflict, err
	case errors.Is(err, fs.ErrNotExist):
		return MutationFailed, projectsource.ErrSourceNotFound
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrRootDetached), isCheckoutGone(err):
		return MutationFailed, err
	case errors.Is(err, fs.ErrPermission):
		return MutationPrepared, &UnreadFile{RootID: rootID, Path: path, Cause: err}
	case notASavedFile(err):
		return MutationConflict, errors.Join(projectsource.ErrSourceWriteConflict, err)
	case errors.As(err, &failure):
		return MutationPrepared, &UnreadFile{RootID: rootID, Path: path, Cause: err}
	}
	return MutationPrepared, err
}

// notASavedFile reports a path that holds something no save writes: a folder, a
// link, or more than a document can hold.
func notASavedFile(err error) bool {
	for _, other := range []error{syscall.EISDIR, syscall.ENOTDIR, syscall.ELOOP, fseffect.ErrSymlink, fseffect.ErrInvalidPath,
		projectsource.ErrSourcePathDenied, projectsource.ErrSourceWriteTooLarge} {
		if errors.Is(err, other) {
			return true
		}
	}
	return false
}
