package sourceledger

import (
	"context"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// movedDocuments collects the editor documents one recording carried along.
type movedDocuments struct {
	ids []string
	ctx func() context.Context
}

// OnDocumentsMoved reports the editor documents a settled recording moved or
// removed. The transaction may have rolled back, so the receiver reads them again.
func (s *Store) OnDocumentsMoved(fn func(context.Context, []string)) {
	s.documentsMoved.Store(&fn)
}

// follow moves the documents of an entry whose record puts it at another
// place. A file recorded away from its last place moved, whatever the operation.
func (d *movedDocuments) follow(ctx context.Context, q *db.Queries, in RecordInput, prior *db.SourceBranchHeads) error {
	move := db.EditorDocumentMove{ProjectID: in.ProjectID, FromBranchID: in.BranchID.String(), ToBranchID: in.BranchID.String(),
		ToRootID: in.RootID, To: in.Path, At: in.TS}
	switch {
	case in.Op == api.SourceChangeOpDelete:
		if in.MovedTo == nil {
			return nil
		}
		move.FromRootID, move.From = in.RootID, in.Path
		move.ToBranchID, move.ToRootID, move.To = in.MovedTo.BranchID.String(), in.MovedTo.RootID, in.MovedTo.Path
	case in.Op == api.SourceChangeOpRename && in.FromPath != "":
		move.FromRootID, move.From = in.FromRootID, in.FromPath
	case prior != nil && (prior.RootID != in.RootID || prior.Path != in.Path):
		move.FromRootID, move.From = prior.RootID, prior.Path
	default:
		return nil
	}
	ids, err := db.MoveEditorDocuments(ctx, q, move)
	if err != nil || d == nil || len(ids) == 0 {
		return err
	}
	d.ids = append(d.ids, ids...)
	d.ctx = func() context.Context { return context.WithoutCancel(ctx) }
	return nil
}

func (d movedDocuments) publish(s *Store) {
	if len(d.ids) == 0 {
		return
	}
	if fn := s.documentsMoved.Load(); fn != nil {
		(*fn)(d.ctx(), d.ids)
	}
}
