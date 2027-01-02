package testutil

import "context"

// CompleteBranchWorkspace accepts branch metadata operations.
type CompleteBranchWorkspace struct{}

func (CompleteBranchWorkspace) ValidateMeta(context.Context) error { return nil }
