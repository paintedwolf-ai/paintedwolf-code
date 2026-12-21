package sourceledger

import (
	"context"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcesnapshot"
)

// VerificationState binds evidence to admitted source content, not watcher activity.
// A moving or unavailable snapshot supplies no current passing evidence.
func VerificationState(ctx context.Context, source *Inventory, root string) (revision, rootDigest string) {
	return VerificationIdentity(verificationSnapshot(ctx, source, root, sourcesnapshot.Request{}))
}

// SettledVerificationState flushes the root's watcher barrier before capturing
// source content, for authoritative gate evaluation. An unsettled wait fails
// closed by returning no current revision.
func SettledVerificationState(ctx context.Context, source *Inventory, root string) (revision, rootDigest string) {
	return VerificationIdentity(verificationSnapshot(ctx, source, root, sourcesnapshot.Request{Settle: true}))
}

// FailureSourceSnapshot compares repeated commands against admitted content.
// An unproven watcher barrier requires a direct survey for this comparison.
func FailureSourceSnapshot(ctx context.Context, source *Inventory, root string) (sourcesnapshot.Snapshot, error) {
	return verificationSnapshot(ctx, source, root, sourcesnapshot.Request{
		Settle: true, Verify: sourcesnapshot.VerifyContentOnLag,
	})
}

func verificationSnapshot(ctx context.Context, source *Inventory, root string, req sourcesnapshot.Request) (sourcesnapshot.Snapshot, error) {
	if source == nil || source.snapshots == nil || strings.TrimSpace(root) == "" {
		return sourcesnapshot.Snapshot{}, nil
	}
	req.Roots = []sourcesnapshot.Root{{Path: root}}
	snapshot, err := source.snapshots.Ensure(ctx, req)
	if err != nil {
		slog.WarnContext(ctx, "Observe verification source", "error", err)
	}
	return snapshot, err
}

// VerificationIdentity admits only complete, exact source observations.
func VerificationIdentity(snapshot sourcesnapshot.Snapshot, err error) (revision, rootDigest string) {
	if err != nil || snapshot.Quality != sourcesnapshot.CaptureExact || snapshot.AdmissionMode == sourcesnapshot.AdmissionScopeBounded {
		return "", ""
	}
	return snapshot.MerkleSHA256, snapshot.RootsKey
}
