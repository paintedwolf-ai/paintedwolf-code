package migrations

import _ "embed"

//go:embed checkpoint_family_scopes.sql
var checkpointFamilyScopesSQL []byte

// CheckpointFamilyScopes recreates pending_checkpoint_scopes to span every
// ancestor session in a worker family, without rewriting rows.
func CheckpointFamilyScopes() Part { return sqlPart(checkpointFamilyScopesSQL, 0) }
