package toolcontract

import (
	"crypto/sha256"
	"encoding/binary"
)

// DatabaseArgument is the reviewed argument of a session database command that
// says which kind of database it opened.
const DatabaseArgument = "database"

// DatabaseBatch is transient detection evidence from the bound, session-only
// SQL owner. It grants no approval and never travels in wire arguments.
type DatabaseBatch struct{ digest [32]byte }

// BoundDatabaseBatch seals one reached execution and its already decoded argv.
// Only the managed owner can issue this, after binding an authorized lease.
func BoundDatabaseBatch(execution string, argv []string) DatabaseBatch {
	if execution == "" || len(argv) < 3 || !IsSessionDatabaseCommand(argv[0]) {
		return DatabaseBatch{}
	}
	h := sha256.New()
	write := func(s string) {
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(s)))
		h.Write(size[:])
		h.Write([]byte(s))
	}
	write(execution)
	for _, s := range argv {
		write(s)
	}
	var batch DatabaseBatch
	h.Sum(batch.digest[:0])
	return batch
}

// SessionDatabase reports proof only for the exact operation this batch reached.
func (s ExecutionStage) SessionDatabase() bool {
	return IsSessionDatabaseCommand(s.OperationID) && s.DatabaseBatch != (DatabaseBatch{}) && s.DatabaseBatch == BoundDatabaseBatch(s.ExecutionID, s.Argv)
}
