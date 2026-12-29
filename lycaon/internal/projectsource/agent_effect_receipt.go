package projectsource

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourceeffect"
)

// EffectCommitted reports whether a previously admitted operation ID already
// has a committed receipt matching effect. It returns (false, nil) when the ID
// has never been admitted.
func (s *SourceMutationService) EffectCommitted(ctx context.Context, effect sourceeffect.Plan) (bool, error) {
	if s == nil || s.Journal == nil || effect.Record.ProjectID == "" {
		return false, fmt.Errorf("durable source mutation service required")
	}
	id := effect.Record.OperationID
	if id == "" {
		return false, nil
	}
	digestHex, err := agentEffectDigest(effect)
	if err != nil {
		return false, err
	}
	unlock, err := s.operationLocks.Acquire(ctx, id)
	if err != nil {
		return false, err
	}
	defer unlock()

	existing, found, err := s.Journal.load(ctx, id)
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	if existing.ProjectID != effect.Record.ProjectID || existing.InputDigest != digestHex {
		return false, ErrSourceMutationConflict
	}
	switch existing.Status {
	case SourceMutationCommitted:
		return true, nil
	case SourceMutationPrepared, SourceMutationFileApplied:
		if err := s.recoverAgentEffect(ctx, existing); err != nil {
			return false, err
		}
		if existing.Status == SourceMutationCommitted {
			return true, nil
		}
		return false, fmt.Errorf("%w: operation %s status %s", ErrSourceMutationDiverged, id, existing.Status)
	default:
		return false, fmt.Errorf("%w: operation %s status %s", ErrSourceMutationDiverged, id, existing.Status)
	}
}

func agentEffectDigest(effect sourceeffect.Plan) (string, error) {
	effect.Record.BeforeSize = max(effect.Record.BeforeSize, int64(len(effect.Record.Before)))
	effect.Record.AfterSize = max(effect.Record.AfterSize, int64(len(effect.Record.After)))
	if len(effect.Record.Before) > sourceblob.MaxRevisionContentBytes {
		effect.Record.Before = nil
	}
	if len(effect.Record.After) > sourceblob.MaxRevisionContentBytes {
		effect.Record.After = nil
	}
	effect.Record.TS = time.Time{}
	effect.Change.TS = time.Time{}
	input, err := json.Marshal(effect)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(input)
	return hex.EncodeToString(digest[:]), nil
}
