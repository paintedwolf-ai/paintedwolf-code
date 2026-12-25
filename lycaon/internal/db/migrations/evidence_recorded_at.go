package migrations

import _ "embed"

//go:embed evidence_recorded_at.sql
var evidenceRecordedAtSQL []byte

// EvidenceRecordedAt adds the time a result was recorded. Existing records keep
// NULL: no earlier build stored it.
func EvidenceRecordedAt() Part { return sqlPart(evidenceRecordedAtSQL, 0) }
