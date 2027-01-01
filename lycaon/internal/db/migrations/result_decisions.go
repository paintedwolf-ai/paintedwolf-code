package migrations

import _ "embed"

//go:embed result_decisions.sql
var resultDecisionsSQL []byte

// ResultDecisions keeps the decisions on a worker's changes as rows.
func ResultDecisions() Part { return sqlPart(resultDecisionsSQL, 0) }
