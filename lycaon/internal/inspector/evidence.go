package inspector

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
)

// DefaultEvidenceDir is the subdirectory under a project's host data dir for evidence JSONL.
const DefaultEvidenceDir = "evidence"

// evidenceSlotDir turns a slot or kind-prefixed handle (such as "scan:<id>")
// into a plain directory segment with no kind prefix.
func evidenceSlotDir(slot string) string {
	if _, id, ok := strings.Cut(slot, ":"); ok && id != "" {
		return id
	}
	return slot
}

// EvidencePath returns the JSONL path for a gate type.
// Layout: {root}/{run_id}/{slot_id}/{type}.jsonl (omitting {run_id} when empty).
func EvidencePath(root, runID, slot string, gateType evidence.GateType) string {
	slotDir := evidenceSlotDir(slot)
	if runID == "" {
		return root + "/" + slotDir + "/" + string(gateType) + ".jsonl"
	}
	return root + "/" + runID + "/" + slotDir + "/" + string(gateType) + ".jsonl"
}

// legacyEvidencePath returns the pre-plain-id disk path when slot carried a
// kind prefix (for example "scan:<id>") written by earlier builds.
func legacyEvidencePath(root, runID, slot string, gateType evidence.GateType) (string, bool) {
	if evidenceSlotDir(slot) == slot {
		return "", false
	}
	if runID == "" {
		return root + "/" + slot + "/" + string(gateType) + ".jsonl", true
	}
	return root + "/" + runID + "/" + slot + "/" + string(gateType) + ".jsonl", true
}

// EvidenceStore appends evidence records to JSONL files on disk.
type EvidenceStore interface {
	Append(ctx context.Context, projectDir string, record evidence.Record) error
	ReadAll(ctx context.Context, projectDir, runID, slot string, gateType evidence.GateType) ([]evidence.Record, error)
}
