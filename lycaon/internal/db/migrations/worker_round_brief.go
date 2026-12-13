package migrations

import _ "embed"

//go:embed worker_round_brief.sql
var workerRoundBriefSQL []byte

// WorkerRoundBrief records each worker round's brief. Existing rounds keep an
// empty brief: nothing typed says which brief they started from.
func WorkerRoundBrief() Part { return sqlPart(workerRoundBriefSQL, 0) }
