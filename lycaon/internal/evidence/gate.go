package evidence

import "time"

// Reserved artifact keys on a gate record: the citation channels a verdict
// carries beside its schema members. One spelling, since the stamping,
// anchoring, and reporting sides all read them.
const (
	CitedEvidenceArtifactKey = "cited_evidence"
	CitedURLsArtifactKey     = "cited_urls"
)

// IsCitationChannel reports whether key is one of the reserved citation channels.
func IsCitationChannel(key string) bool {
	return key == CitedEvidenceArtifactKey || key == CitedURLsArtifactKey
}

// GateRecord builds a new inspector gate row in the unified Record shape,
// defaulting a zero timestamp to the current UTC time.
func GateRecord(
	gateType GateType,
	slot, runID string,
	verdict GateVerdict,
	summary string,
	artifacts map[string]any,
	inspectorAgent, model, headSHA string,
	attempt int,
	at time.Time,
) Record {
	if at.IsZero() {
		at = time.Now().UTC()
	}
	return StoredGateRecord(
		gateType, slot, runID, verdict, summary, artifacts,
		inspectorAgent, model, headSHA, attempt, at,
	)
}

// StoredGateRecord reconstructs a persisted inspector gate row without
// fabricating a timestamp when the stored row omitted one.
func StoredGateRecord(
	gateType GateType,
	slot, runID string,
	verdict GateVerdict,
	summary string,
	artifacts map[string]any,
	inspectorAgent, model, headSHA string,
	attempt int,
	at time.Time,
) Record {
	recordedAt := ""
	if !at.IsZero() {
		recordedAt = at.UTC().Format(time.RFC3339Nano)
	}
	return Record{
		GateType:       string(gateType),
		Slot:           slot,
		RunID:          runID,
		GateVerdict:    string(verdict),
		Summary:        summary,
		Artifacts:      artifacts,
		InspectorAgent: inspectorAgent,
		GateModel:      model,
		Attempt:        attempt,
		HeadSHA:        headSHA,
		RecordedAt:     recordedAt,
	}
}

// TypedGateType returns the gate type for a gate row.
func (r Record) TypedGateType() GateType {
	return GateType(r.GateType)
}

// TypedGateVerdict returns the gate verdict for a gate row.
func (r Record) TypedGateVerdict() GateVerdict {
	return GateVerdict(r.GateVerdict)
}

// GateAt parses RecordedAt for gate rows.
func (r Record) GateAt() time.Time {
	if r.RecordedAt == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, r.RecordedAt)
	if err != nil {
		t, _ = time.Parse(time.RFC3339, r.RecordedAt)
	}
	return t
}
