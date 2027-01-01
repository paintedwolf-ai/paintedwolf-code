package draftrows

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/inputs"
	"github.com/lycaon/lycaon/internal/workflow/rowcolumns"
)

// Proposals applies the workflow_proposals relation. A proposal starts nothing:
// the user starts the workflow.
type Proposals struct {
	Resolver *catalog.Resolver
	Scaffold *inputs.Scaffold
}

type proposed struct {
	WorkflowID string `json:"workflow_id"`
	Version    string `json:"version"`
}

// Preparer checks that the user could start what one tool call proposes.
func (s *Proposals) Preparer(projectDir string) Preparer {
	return func(ctx context.Context, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]json.RawMessage, error) {
		return prepareEach(requests, func(r recordrelations.WriteRequest) (proposed, error) {
			cols := rowcolumns.Reader{Row: r.Values}
			p := proposed{WorkflowID: strings.TrimSpace(cols.Text("workflow_id")), Version: strings.TrimSpace(cols.Text("workflow_version"))}
			if cols.Err != nil {
				return p, cols.Err
			}
			return p, s.Resolver.ValidateUserFacingStart(ctx, projectDir, c.SessionID, p.WorkflowID, p.Version)
		})
	}
}

// Act states which workflow is proposed.
func (s *Proposals) Act(r recordrelations.WriteRequest) (recordcommits.Act, error) {
	return recordcommits.Act{Args: map[string]any{"workflow_id": r.Values["workflow_id"], "workflow_version": r.Values["workflow_version"]}}, nil
}

// Validate implements recordcommits.Service.
func (s *Proposals) Validate(_ context.Context, _ *sql.Tx, _ recordcommits.Commit, _ recordcommits.Owed, requests []recordrelations.WriteRequest) error {
	return validate[proposed](requests)
}

// Apply stores the proposal. The last one of a chat counts.
func (s *Proposals) Apply(ctx context.Context, tx *sql.Tx, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	return applyEach(requests, func(p proposed) (string, string, error) {
		return "proposed", workflowdef.ManifestKey(p.WorkflowID, p.Version), s.Scaffold.NoteWorkflowStartProposalTx(ctx, tx, c.SessionID, p.WorkflowID, p.Version)
	})
}
