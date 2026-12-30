package git

import (
	"context"
	"strings"
)

// StashPopResult holds the resolved stash object and the results of the apply
// and drop steps performed by PopStashWith.
type StashPopResult struct {
	OID           string
	Applied       OperationResult
	Dropped       OperationResult
	DropAttempted bool
}

// PopStashWith resolves ref once to its object ID, applies that object via
// operate, and drops it only when apply returns a Succeeded() status. When
// apply ends in conflicts or fails, PopStashWith stops without requesting a
// drop and returns both step results.
func PopStashWith(
	ctx context.Context,
	root, ref string,
	reinstateIndex bool,
	operate func(context.Context, string, OperationRequest) (OperationResult, error),
) (StashPopResult, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		ref = "stash@{0}"
	}
	oid, err := ResolveOptionalObject(ctx, root, ref)
	if err != nil {
		return StashPopResult{}, err
	}
	if oid == "" {
		return StashPopResult{
			Applied: OperationResult{Status: OperationFailed},
		}, nil
	}
	out := StashPopResult{OID: oid}
	applied, err := operate(ctx, root, OperationRequest{
		Kind:           "stash",
		Action:         "apply",
		Ref:            oid,
		ReinstateIndex: reinstateIndex,
	})
	out.Applied = applied
	if err != nil || !applied.Status.Succeeded() {
		return out, err
	}
	out.DropAttempted = true
	dropped, dropErr := operate(ctx, root, OperationRequest{
		Kind:   "stash",
		Action: "drop",
		Ref:    oid,
	})
	out.Dropped = dropped
	return out, dropErr
}
