package migrations

import _ "embed"

//go:embed session_idle_disposition.sql
var sessionIdleDispositionSQL []byte

// SessionIdleDisposition records on each session how its last turn ended.
func SessionIdleDisposition() Part {
	return sqlPart(sessionIdleDispositionSQL, recoveryStorageWriteBytes)
}
