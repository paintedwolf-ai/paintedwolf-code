package git

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
)

// StashPopResult holds the resolved stash object and the results of the apply
// and drop steps performed by PopStashWith.
type StashPopResult struct {
	OID           string
	Applied       OperationResult
	Dropped       OperationResult
	DropAttempted bool
}

// PopStashWith resolves ref once to its object ID, verifies that commit does
// not appear multiple times in the stash list, applies that object via
// operate, and drops it only when apply returns a Succeeded() status.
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
	if dup, err := stashOIDCount(ctx, root, oid); err != nil {
		return StashPopResult{}, err
	} else if dup > 1 {
		return StashPopResult{
			OID: oid,
			Applied: OperationResult{
				Status:      OperationFailed,
				ExitCode:    1,
				Diagnostics: fmt.Sprintf("stash commit %s appears %d times in refs/stash; refusing ambiguous pop before apply", oid, dup),
			},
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

func stashOIDCount(ctx context.Context, root, oid string) (int, error) {
	out, code, err := gitexec.Run(ctx, root, []string{"rev-list", "-g", "--format=%H", "refs/stash"}, hermeticOpts(0))
	if err != nil {
		return 0, err
	}
	if code != 0 {
		return 0, nil
	}
	count := 0
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.TrimSpace(line) == oid {
			count++
		}
	}
	return count, nil
}
