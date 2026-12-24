package editordoc

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/project"
)

// DocumentAt returns the document of a project path, or nil without one.
func (s *Service) DocumentAt(ctx context.Context, p *project.Project, rootID, path string) (*Document, error) {
	d, err := s.store.GetByIdentity(ctx, p.ID, p.BranchForRoot(rootID), rootID, path)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return d, err
}

// ApplyPersonEdit applies the calling person's edit to a document. Text they
// had not saved is saved first, so undoing the edit in the file's history
// returns to that text.
func (a *AgentService) ApplyPersonEdit(ctx context.Context, in DocumentEdit) (*DocumentEditResult, error) {
	s := a.s
	person, err := s.personActor(ctx, actorUser, "")
	if err != nil {
		return nil, err
	}
	in.PersonID = person.personID
	d, err := s.checked(ctx, in.DocumentID, in.ProjectID)
	if err != nil {
		return nil, err
	}
	if d.Revision != in.ExpectedRevision {
		return nil, ErrRevisionConflict
	}
	if d.Dirty && !d.Diverged {
		p, err := s.projectBranch(ctx, d.ProjectID, d.BranchID)
		if err != nil {
			return nil, err
		}
		operationID, err := uuid.Parse(in.OperationID)
		if err != nil {
			return nil, ErrOperationConflict
		}
		saved, err := s.Save(ctx, p, d.ID, "", uuid.NewSHA1(operationID, []byte("unsaved text")).String(), in.SessionID, in.Turn, d.Revision)
		if err != nil {
			return nil, err
		}
		in.ExpectedRevision = saved.Revision
	}
	return s.ApplyEdit(ctx, in)
}
