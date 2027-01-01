package draftrows

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/workflow/composition"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/drafts"
	"github.com/lycaon/lycaon/internal/workflow/rowcolumns"
)

// Compositions applies the workflow_compositions relation.
type Compositions struct {
	Composer *composition.Composer
	Drafts   *drafts.SQL
}

// composed is a checked manifest. The check is made again after any wait.
type composed struct {
	Workflow    string              `json:"workflow"`
	CheckOnly   bool                `json:"check_only,omitempty"`
	Manifest    string              `json:"manifest"`
	Composition *drafts.Composition `json:"composition"`
}

// Preparer checks the workflows that one tool call composes.
func (s *Compositions) Preparer(projectDir string) Preparer {
	return func(_ context.Context, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]json.RawMessage, error) {
		return prepareEach(requests, func(r recordrelations.WriteRequest) (composed, error) {
			return s.check(c.SessionID, projectDir, r)
		})
	}
}

func (s *Compositions) check(sessionID, projectDir string, r recordrelations.WriteRequest) (composed, error) {
	cols := rowcolumns.Reader{Row: r.Values}
	manifest, template := cols.Text("manifest"), cols.Text("template_id")
	params := map[string]any{}
	cols.JSON("params", &params)
	if cols.Err != nil {
		return composed{}, cols.Err
	}
	if (manifest == "") == (template == "") || manifest != "" && len(params) > 0 {
		return composed{}, refuse(r, "one_source", nil)
	}
	source := []byte(manifest)
	if template != "" {
		var err error
		if source, err = s.Composer.ExpandTemplate(template, params); err != nil {
			return composed{}, err
		}
	}
	result, err := s.Composer.Check(composition.ComposeRequest{SessionID: sessionID, ProjectDir: projectDir, ManifestYAML: source})
	if err != nil {
		return composed{}, err
	}
	checkOnly, _ := r.Values["check_only"].(int64)
	return composed{
		Workflow:  workflowdef.ManifestKey(result.Summary.ID, result.Summary.Version),
		CheckOnly: checkOnly != 0, Manifest: result.EffectiveYAML, Composition: result.Composition(),
	}, nil
}

// Act states what the composition is made from.
func (s *Compositions) Act(r recordrelations.WriteRequest) (recordcommits.Act, error) {
	args := map[string]any{}
	for _, column := range []string{"manifest", "template_id", "params", "check_only"} {
		if value := r.Values[column]; value != nil {
			args[column] = value
		}
	}
	return recordcommits.Act{Args: args}, nil
}

// Validate implements recordcommits.Service.
func (s *Compositions) Validate(_ context.Context, _ *sql.Tx, _ recordcommits.Commit, _ recordcommits.Owed, requests []recordrelations.WriteRequest) error {
	return validate[composed](requests)
}

// Apply stores the compositions as drafts of the chat, except those that are
// only checked.
func (s *Compositions) Apply(ctx context.Context, tx *sql.Tx, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	return applyEach(requests, func(p composed) (string, string, error) {
		if p.CheckOnly {
			return "checked", p.Workflow, nil
		}
		return "composed", p.Workflow, s.Drafts.UpsertTx(ctx, tx, c.SessionID, []byte(p.Manifest), drafts.Coordinator, p.Composition)
	})
}
