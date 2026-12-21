package migrations

import _ "embed"

//go:embed worker_round_settlement.sql
var workerRoundSettlementSQL []byte

// WorkerRoundSettlement records how each worker round started and what
// followed its settlement.
func WorkerRoundSettlement() Part { return sqlPart(workerRoundSettlementSQL, 0) }
