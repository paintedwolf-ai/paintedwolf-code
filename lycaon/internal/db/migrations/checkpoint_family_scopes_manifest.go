package migrations

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"fmt"
)

const checkpointFamilyScopesShape = "1fe4043482d6b0a6001bdef9c4acf665207fb04683965edc5c95045bde8fa857"

//go:embed checkpoint_family_scopes.sql
var checkpointFamilyScopesSQL []byte

var checkpointFamilyScopesStep = Step{
	ID:       "checkpoint-family-scopes",
	From:     Baseline{Revision: 5, Shape: sessionDeleteReclamationsShape},
	To:       Baseline{Revision: 5, Shape: checkpointFamilyScopesShape},
	Checksum: "14f2a67a60349c9db95cef4404468a4725700c1c3999a7dbc045c8511917e735",
}

func checkpointFamilyScopesPart() Part {
	return Part{
		Source: checkpointFamilyScopesSQL,
		Writes: func(context.Context, DBTX, uint64) (uint64, error) { return 0, nil },
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, string(checkpointFamilyScopesSQL))
			return err
		},
	}
}

// WithCheckpointFamilyScopes extends every registered revision-5 format through
// session delete reclamations so pending_checkpoint_scopes spans every ancestor
// session in a worker family.
func (r *Registry) WithCheckpointFamilyScopes(target Baseline) (*Registry, error) {
	previous := checkpointFamilyScopesStep.From
	sealed, err := r.WithSessionDeleteReclamations(previous)
	if err != nil {
		return nil, err
	}
	part := checkpointFamilyScopesPart()
	if target != checkpointFamilyScopesStep.To || fmt.Sprintf("%x", sha256.Sum256(part.Source)) != checkpointFamilyScopesStep.Checksum {
		return nil, fmt.Errorf("unrecognized checkpoint family scopes storage format (got %s, want %s)", target.Shape, checkpointFamilyScopesStep.To.Shape)
	}
	sealed.formatSteps[previous] = composeStep(checkpointFamilyScopesStep, part)
	sealed.current = target
	return sealed, nil
}
