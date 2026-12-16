package scratchexport

import "fmt"

// DestinationEffect carries the normalized destination write effect for
// approval preview, grant identity, batch conflict keys, and audit logs.
// save_as is never a grant-neutral field.
type DestinationEffect struct {
	NormalizedPath   string
	RelPath          string
	BatchConflictKey string
	GrantIdentity    string
	ApprovalPreview  string
	AuditFields      map[string]any
}

// BuildDestinationEffect normalizes rawDest and derives the consistent preview,
// approval/grant identity, batch conflict key, and audit fields for one save_as
// destination write effect.
func BuildDestinationEffect(toolName, rawDest string) (DestinationEffect, error) {
	dest, err := NormalizeDestination(rawDest)
	if err != nil {
		return DestinationEffect{}, err
	}
	return DestinationEffect{
		NormalizedPath:   dest.DisplayPath,
		RelPath:          dest.RelPath,
		BatchConflictKey: "scratch_write:" + dest.DisplayPath,
		GrantIdentity:    fmt.Sprintf("save_as:%s:%s", toolName, dest.DisplayPath),
		ApprovalPreview:  fmt.Sprintf("Create %s from %s result (no-clobber)", dest.DisplayPath, toolName),
		AuditFields: map[string]any{
			"save_as_normalized": dest.DisplayPath,
			"save_as_rel_path":   dest.RelPath,
			"save_as_tool":       toolName,
			"save_as_effect":     "create_scratch_file",
		},
	}, nil
}
