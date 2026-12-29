package inspector

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/evidence"
)

// SimpleInspector records JSONL evidence.
type SimpleInspector struct {
	Store      EvidenceStore
	ProjectDir RunProjectDir
}

// NewSimpleInspector constructs an inspector over store, or the default JSONL store.
func NewSimpleInspector(store EvidenceStore) *SimpleInspector {
	if store == nil {
		store = NewJSONLStore(DefaultEvidenceDir)
	}
	return &SimpleInspector{Store: store}
}

// RecordEvidence appends one evidence record.
func (i *SimpleInspector) RecordEvidence(ctx context.Context, runID, slot string, rec evidence.Record) error {
	if i == nil || i.Store == nil {
		return fmt.Errorf("inspector store not configured")
	}
	rec.RunID = runID
	rec.Slot = slot
	projectDir, err := i.projectDir(ctx, runID)
	if err != nil {
		return err
	}
	return i.Store.Append(ctx, projectDir, rec)
}

// RunProjectDir resolves project directory for a delegation.
type RunProjectDir func(ctx context.Context, runID string) (string, error)

func (i *SimpleInspector) projectDir(ctx context.Context, runID string) (string, error) {
	if i != nil && i.ProjectDir != nil {
		return i.ProjectDir(ctx, runID)
	}
	return "", fmt.Errorf("delegation project dir lookup not configured")
}

var _ Inspector = (*SimpleInspector)(nil)
