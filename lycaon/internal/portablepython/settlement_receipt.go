package portablepython

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// CommitKind classifies a settlement receipt's commit shape.
type CommitKind string

const (
	CommitKindRootOnly     CommitKind = "root_only"
	CommitKindFileOnly     CommitKind = "file_only"
	CommitKindMixed        CommitKind = "mixed"
	CommitKindPlanOnly     CommitKind = "plan_only"
	CommitKindFindingsOnly CommitKind = "findings_only"
)

// OverlayOutboxPayload is the durable JSON body stored in main.howl_outbox
// (for mixed commits) or on SettlementDecision (for file-only commits).
type OverlayOutboxPayload struct {
	ExecutionID string                               `json:"execution_id"`
	Root        string                               `json:"root,omitempty"`
	Generation  int64                                `json:"generation,omitempty"`
	Mutations   []pythondocuments.StagedFileMutation `json:"mutations"`
}

// SettlementDecision is the durable receipt of one invocation's settlement
// outcome so retries and restarts read the decision instead of replaying.
type SettlementDecision struct {
	ExecutionID      string                               `json:"execution_id"`
	Kind             CommitKind                           `json:"kind"`
	Decision         DatabaseOutcome                      `json:"decision"`
	Code             string                               `json:"code,omitempty"`
	Reason           string                               `json:"reason,omitempty"`
	Objects          []string                             `json:"objects,omitempty"`
	RootOutcomes     []DatabaseRootOutcome                `json:"root_outcomes,omitempty"`
	OverlayPending   bool                                 `json:"overlay_pending,omitempty"`
	OutboxRoot       string                               `json:"outbox_root,omitempty"`
	OutboxID         string                               `json:"outbox_id,omitempty"`
	OverlayMutations []pythondocuments.StagedFileMutation `json:"overlay_mutations,omitempty"`
	RestoreAvailable bool                                 `json:"restore_available,omitempty"`
	FileReport       *pythonruntime.SettlementReport      `json:"file_report,omitempty"`
	CommittedSteps   []string                             `json:"committed_steps,omitempty"`
}

// ToDatabaseSettlement projects a durable SettlementDecision onto the
// ToolResponse's DatabaseSettlement surface.
func (d SettlementDecision) ToDatabaseSettlement() *DatabaseSettlement {
	return &DatabaseSettlement{
		Outcome:          d.Decision,
		ExecutionID:      d.ExecutionID,
		Roots:            len(d.RootOutcomes),
		RootOutcomes:     append([]DatabaseRootOutcome(nil), d.RootOutcomes...),
		OverlayPending:   d.OverlayPending,
		RestoreAvailable: d.RestoreAvailable,
		Code:             d.Code,
		Reason:           d.Reason,
		Objects:          append([]string(nil), d.Objects...),
		CommittedSteps:   append([]string(nil), d.CommittedSteps...),
	}
}

// SettlementReceiptStore persists durable SettlementDecisions atomically via
// fseffect so retries and restarts observe the committed outcome without
// re-executing the invocation.
type SettlementReceiptStore struct {
	mu    sync.Mutex
	dir   string
	inMem map[string]SettlementDecision
}

// NewSettlementReceiptStore opens or creates a disk-backed receipt store at
// dir, or an in-memory store when dir is empty.
func NewSettlementReceiptStore(dir string) (*SettlementReceiptStore, error) {
	dir = strings.TrimSpace(dir)
	if dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create settlement receipt dir: %w", err)
		}
	}
	return &SettlementReceiptStore{
		dir:   dir,
		inMem: make(map[string]SettlementDecision),
	}, nil
}

func (s *SettlementReceiptStore) pathFor(executionID string) (string, error) {
	if executionID == "" || strings.ContainsAny(executionID, "/\\\x00") || executionID == "." || executionID == ".." {
		return "", errors.New("invalid settlement execution id")
	}
	return filepath.Join(s.dir, executionID+".json"), nil
}

// Save atomically persists a SettlementDecision.
func (s *SettlementReceiptStore) Save(decision SettlementDecision) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dir == "" {
		s.inMem[decision.ExecutionID] = decision
		return nil
	}
	p, err := s.pathFor(decision.ExecutionID)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(decision)
	if err != nil {
		return err
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(p),
		Source:   bytes.NewReader(raw),
		Mode:     0o600,
		DirMode:  0o700,
	})
	return err
}

// Load reads a persisted SettlementDecision for executionID.
func (s *SettlementReceiptStore) Load(executionID string) (*SettlementDecision, bool, error) {
	if s == nil || executionID == "" {
		return nil, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dir == "" {
		d, ok := s.inMem[executionID]
		if !ok {
			return nil, false, nil
		}
		return &d, true, nil
	}
	p, err := s.pathFor(executionID)
	if err != nil {
		return nil, false, err
	}
	raw, err := os.ReadFile(p) // #nosec G304 -- path is validated under s.dir.
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var d SettlementDecision
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, false, err
	}
	return &d, true, nil
}

// RetryPendingOverlay drains a pending file-overlay outbox entry (either from
// main.howl_outbox for a mixed commit, or from the durable receipt for a
// file-only commit), updating the durable receipt atomically.
func RetryPendingOverlay(
	ctx context.Context,
	receipts *SettlementReceiptStore,
	executionID string,
	store pythondocuments.DocumentStore,
	dbBroker shell.Broker,
	dbOperand string,
	budget relation.Budget,
) (*SettlementDecision, error) {
	dec, ok, err := receipts.Load(executionID)
	if err != nil || !ok {
		return nil, err
	}
	if !dec.OverlayPending {
		return dec, nil
	}
	var mutations []pythondocuments.StagedFileMutation
	outboxID := dec.OutboxID
	if outboxID != "" && dbBroker != nil && dbOperand != "" {
		entries, readErr := shell.ReadOverlayOutbox(ctx, shell.Invocation{
			Args:        []string{dbOperand},
			Broker:      dbBroker,
			Budget:      budget,
			OperationID: executionID + ":outbox-read",
		})
		if readErr != nil {
			return dec, readErr
		}
		for _, e := range entries {
			if e.ID == outboxID {
				var payload OverlayOutboxPayload
				if err := json.Unmarshal(e.Payload, &payload); err != nil {
					return dec, err
				}
				mutations = payload.Mutations
				break
			}
		}
	} else {
		mutations = dec.OverlayMutations
	}

	report, pubErr := pythondocuments.PublishMutations(ctx, store, mutations)
	dec.FileReport = report
	if pubErr == nil {
		if outboxID != "" && dbBroker != nil && dbOperand != "" {
			_ = shell.DeleteOverlayOutbox(ctx, shell.Invocation{
				Args:        []string{dbOperand},
				Broker:      dbBroker,
				Budget:      budget,
				OperationID: executionID + ":outbox-del",
			}, outboxID)
		}
		dec.Decision = DatabasePublished
		dec.OverlayPending = false
		dec.OverlayMutations = nil
		dec.CommittedSteps = appendUniqueStep(dec.CommittedSteps, "overlay_publish")
		return dec, receipts.Save(*dec)
	}

	var conflictErr *pythondocuments.RevisionConflictError
	if errors.As(pubErr, &conflictErr) {
		if outboxID != "" && dbBroker != nil && dbOperand != "" {
			_ = shell.DeleteOverlayOutbox(ctx, shell.Invocation{
				Args:        []string{dbOperand},
				Broker:      dbBroker,
				Budget:      budget,
				OperationID: executionID + ":outbox-del",
			}, outboxID)
		}
		dec.Decision = DatabasePartialSettlement
		dec.OverlayPending = false
		dec.OverlayMutations = nil
		dec.Reason = "file_conflict"
		if len(dec.RootOutcomes) > 0 {
			dec.RestoreAvailable = true
			for i := range dec.RootOutcomes {
				if dec.RootOutcomes[i].Outcome == DatabasePublished {
					dec.RootOutcomes[i].RestoreAvailable = true
					dec.RootOutcomes[i].RestoreGeneration = dec.RootOutcomes[i].Generation
				}
			}
		}
		return dec, errors.Join(pubErr, receipts.Save(*dec))
	}

	// Transient failure: keep outbox entry and OverlayPending=true for retry.
	dec.Decision = DatabaseOverlayPending
	dec.OverlayPending = true
	return dec, errors.Join(pubErr, receipts.Save(*dec))
}

func appendUniqueStep(steps []string, step string) []string {
	for _, s := range steps {
		if s == step {
			return steps
		}
	}
	return append(steps, step)
}
