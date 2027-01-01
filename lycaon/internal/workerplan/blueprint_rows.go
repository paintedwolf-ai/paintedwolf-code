package workerplan

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// Blueprints applies the blueprint_plans relation: a row plans the workers that
// an approved Blueprint asks for, and starts none of them.
type Blueprints struct{ Plan *Service }

// BlueprintPreparer reads the Blueprints for the rows of one tool call.
type BlueprintPreparer struct {
	Plan          *Service
	ProjectID     string
	WorkspacePath string
}

var (
	_ recordcommits.Service  = (*Blueprints)(nil)
	_ recordcommits.Preparer = BlueprintPreparer{}
)

// Prepare reads each Blueprint as it is approved now.
func (p BlueprintPreparer) Prepare(ctx context.Context, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, len(requests))
	for i, r := range requests {
		path, _ := r.Values["blueprint_path"].(string)
		seed, err := p.Plan.ReadSeed(ctx, SeedRequest{
			Actor: coordinator(c.SessionID), ProjectID: p.ProjectID, WorkspacePath: p.WorkspacePath, BlueprintPath: path,
		})
		if err != nil {
			return nil, refusedBlueprint(r, err)
		}
		if out[i], err = json.Marshal(seed); err != nil {
			return nil, fmt.Errorf("encode blueprint plan: %w", err)
		}
	}
	return out, nil
}

// Act states which Blueprint the workers come from.
func (b *Blueprints) Act(r recordrelations.WriteRequest) (recordcommits.Act, error) {
	return recordcommits.Act{Args: map[string]any{"blueprint_path": r.Values["blueprint_path"]}}, nil
}

// Validate refuses a row that was never completed.
func (b *Blueprints) Validate(_ context.Context, _ *sql.Tx, _ recordcommits.Commit, _ recordcommits.Owed, requests []recordrelations.WriteRequest) error {
	for _, r := range requests {
		if _, err := decodeSeed(r); err != nil {
			return err
		}
	}
	return nil
}

// Apply plans the workers.
func (b *Blueprints) Apply(ctx context.Context, tx *sql.Tx, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	out := make([]recordcommits.RowResult, len(requests))
	for i, r := range requests {
		seed, err := decodeSeed(r)
		if err != nil {
			return nil, err
		}
		id, _ := r.ID.(string)
		roster, err := b.Plan.PlantTx(ctx, tx, coordinator(c.SessionID), "blueprint_plans:"+id, seed)
		if err != nil {
			return nil, refusedBlueprint(r, err)
		}
		work := make([]string, len(roster.Legs))
		for j, leg := range roster.Legs {
			work[j] = leg.WorkID
		}
		out[i] = recordcommits.RowResult{RowID: id, Changed: true, Outcome: "planned", Other: strings.Join(work, ", ")}
	}
	return out, nil
}

func decodeSeed(r recordrelations.WriteRequest) (Seed, error) {
	var seed Seed
	if err := json.Unmarshal(r.Prepared, &seed); err != nil {
		return seed, fmt.Errorf("%w: blueprint plan %d: %w", recordcommits.ErrPreparedUnreadable, r.Position, err)
	}
	return seed, nil
}

func refusedBlueprint(r recordrelations.WriteRequest, err error) error {
	reject := toolrejection.AsToolReject(err)
	if reject == nil {
		return err
	}
	return &recordrelations.RequestRefusedError{Relation: r.Relation, Position: r.Position, Code: reject.Code, Data: reject.Data}
}
