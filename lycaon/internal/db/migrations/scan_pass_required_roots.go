package migrations

import _ "embed"

//go:embed scan_pass_required_roots.sql
var scanPassRequiredRootsSQL []byte

// ScanPassRequiredRoots freezes required roots and incarnations on scan passes
// at creation and stores per-root proof completion records.
func ScanPassRequiredRoots() Part { return sqlPart(scanPassRequiredRootsSQL, 0) }
