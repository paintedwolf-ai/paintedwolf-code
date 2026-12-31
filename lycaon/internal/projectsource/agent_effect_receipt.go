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

// InspectEffectReceipt reports the journaled state of a previously admitted
// operation ID matching effect.
func (s *SourceMutationService) InspectEffectReceipt(ctx context.Context, effect sourceeffect.Plan) (sourceeffect.EffectReceiptStatus, error) {
	if s == nil || s.Journal == nil || effect.Record.ProjectID == "" {
		return "", fmt.Errorf("durable source mutation service required")
	}
	id := effect.Record.OperationID
	if id == "" {
		return sourceeffect.EffectReceiptNotFound, nil
	}
	digestHex, err := agentEffectDigest(effect)
	if err != nil {
		return "", err
	}
	unlock, err := s.operationLocks.Acquire(ctx, id)
	if err != nil {
		return "", err
	}
	defer unlock()

	existing, found, err := s.Journal.load(ctx, id)
	if err != nil {
		return "", err
	}
	if !found {
		return sourceeffect.EffectReceiptNotFound, nil
	}
	if existing.ProjectID != effect.Record.ProjectID || existing.InputDigest != digestHex {
		return "", ErrSourceMutationConflict
	}
	switch existing.Status {
	case SourceMutationCommitted:
		return sourceeffect.EffectReceiptCommitted, nil
	case SourceMutationPrepared, SourceMutationFileApplied:
		if err := s.recoverAgentEffect(ctx, existing); err != nil {
			return "", err
		}
		if existing.Status == SourceMutationCommitted {
			return sourceeffect.EffectReceiptCommitted, nil
		}
		return sourceeffect.EffectReceiptUnapplied, nil
	case SourceMutationFailed:
		return sourceeffect.EffectReceiptFailed, nil
	case SourceMutationDiverged:
		return sourceeffect.EffectReceiptUnapplied, nil
	default:
		return "", fmt.Errorf("unknown source mutation status %q", existing.Status)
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
