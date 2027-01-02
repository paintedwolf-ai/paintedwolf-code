package draftrows

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/workflow/composition"
	"github.com/lycaon/lycaon/internal/workflow/drafts"
	"github.com/lycaon/lycaon/internal/workflow/rowcolumns"
)

// Saves applies the workflow_saves relation: a draft of the chat becomes a
// workflow file of the project.
type Saves struct {
	Persister *composition.Persister
	Drafts    *drafts.SQL
}

// Preparer checks the drafts that one tool call saves into projectDir.
func (s *Saves) Preparer(projectDir string) Preparer {
	return func(ctx context.Context, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]json.RawMessage, error) {
		var prepared []composition.Publication
		return prepareEach(requests, func(r recordrelations.WriteRequest) (composition.Publication, error) {
			cols := rowcolumns.Reader{Row: r.Values}
			req := composition.PersistRequest{
				SessionID: c.SessionID, ProjectDir: projectDir, Confirm: true, CreatedBy: drafts.Coordinator,
				WorkflowID: cols.Text("workflow_id"), Version: cols.Text("workflow_version"), Trigger: cols.Text("trigger_label"),
			}
			if cols.Err != nil {
				return composition.Publication{}, cols.Err
			}
			if projectDir == "" {
				return composition.Publication{}, refuse(r, "no_folder", nil)
			}
			publication, err := s.Persister.Plan(ctx, req)
			if err != nil {
				return composition.Publication{}, err
			}
			if err := publication.Beside(prepared); err != nil {
				return composition.Publication{}, err
			}
			prepared = append(prepared, *publication)
			return *publication, nil
		})
	}
}

// Act states the file and what becomes of its content, so that the person's
// rules for workflow files decide and an answer holds for this change alone.
func (s *Saves) Act(r recordrelations.WriteRequest) (recordcommits.Act, error) {
	p, err := decode[composition.Publication](r)
	if err != nil {
		return recordcommits.Act{}, err
	}
	return recordcommits.Act{
		Args: map[string]any{"path": p.Path, "content": p.YAML},
		Files: []recordcommits.ActFile{{
			Path: p.File(), Write: true,
			Change: &recordcommits.ContentChange{Before: p.Before, Exists: p.Exists, After: []byte(p.YAML)},
		}},
	}, nil
}

// Enter checks every file before the first is written, so that a commit saves
// all of its workflows or none. It keeps other workflows out of the project
// until leave. All files of a commit belong to the project of its call.
func (s *Saves) Enter(ctx context.Context, _ recordcommits.Commit, requests []recordrelations.WriteRequest) (leave func(), err error) {
	publications := make([]composition.Publication, len(requests))
	for i, r := range requests {
		if publications[i], err = decode[composition.Publication](r); err != nil {
			return nil, err
		}
	}
	leave, err = composition.LockProject(ctx, publications[0].ProjectDir)
	if err != nil {
		return nil, err
	}
	for i, p := range publications {
		if err := s.Persister.Check(ctx, p); err != nil {
			leave()
			return nil, refusal(requests[i], err)
		}
	}
	return leave, nil
}

// Validate refuses a save that was never completed. Enter checks its file.
func (s *Saves) Validate(_ context.Context, _ *sql.Tx, _ recordcommits.Commit, _ recordcommits.Owed, requests []recordrelations.WriteRequest) error {
	return validate[composition.Publication](requests)
}

// Apply writes the files and consumes the drafts. A commit that is applied again
// after a stop writes the same bytes, and the draft goes only with the commit.
func (s *Saves) Apply(ctx context.Context, tx *sql.Tx, _ recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	return applyEach(requests, func(p composition.Publication) (string, string, error) {
		if err := p.Write(); err != nil {
			return "", "", err
		}
		return "saved", p.Path, s.Drafts.DeletePublishedTx(ctx, tx, p.Draft)
	})
}
