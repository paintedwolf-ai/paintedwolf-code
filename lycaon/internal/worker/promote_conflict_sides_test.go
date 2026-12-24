package worker

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Each side that was not read is named, and none of its absent text is shown as
// if it were an empty file.
func TestConflictMenuNamesWhatItCouldNotRead(t *testing.T) {
	store := openRecoveryCheckpointStore(t)
	blob := func(content string) string {
		sha, _, err := store.WriteBlobBytes([]byte(content))
		testutil.FailErr(t, "store version", err)
		return sha
	}
	lost := strings.Repeat("0", 64)
	const base, project, worker = "a\nb\nc\nd\ne\n", "a\nx\nc\nd\ne\n", "a\nb\nc\ny\ne\n"
	bases := map[string]layeredfs.BaseCapture{
		"read":   {Kind: layeredfs.EntryRegular, SHA256: blob(base)},
		"absent": {Kind: layeredfs.EntryAbsent},
		"unread": {Kind: layeredfs.EntryRegular, SHA256: lost},
		"none":   {},
		"link":   {Kind: layeredfs.EntrySymlink, LinkTarget: "elsewhere"},
	}
	for baseState, baseCapture := range bases {
		for _, projectState := range []string{"read", "unread", "absent", "link"} {
			for _, workerState := range []string{"read", "unread", "absent"} {
				conf := checkpoint.PromotionConflict{Kind: checkpoint.ConflictContentOverlap, Message: "both changed", Base: baseCapture}
				prim := promotePrimarySnapshot{content: []byte(project), exists: true}
				conf.TargetObservation.Kind = layeredfs.EntryRegular
				switch projectState {
				case "unread":
					prim = promotePrimarySnapshot{unread: true}
				case "absent":
					prim, conf.TargetObservation.Kind = promotePrimarySnapshot{}, layeredfs.EntryAbsent
				case "link":
					conf.TargetObservation.Kind = layeredfs.EntrySymlink
				}
				switch workerState {
				case "read":
					conf.WorkerFinal.SHA256 = blob(worker)
				case "unread":
					conf.WorkerFinal.SHA256 = lost
				}
				got := convertCheckpointConflict(store, prim, conf, "f")
				state := baseState + " base, " + projectState + " project, " + workerState + " worker"

				unread := projectState == "unread" || workerState == "unread"
				if (got.Reason == promoteReasonUnreadable) != unread {
					t.Errorf("%s: reason %q", state, got.Reason)
				}
				if unread && got.Base+got.Primary+got.Branch != "" {
					t.Errorf("%s: shows text beside a version it could not read", state)
				}
				ready := readyResolutionForConflict(got)
				// Only these edits, next to a base that was read, do not overlap.
				merges := baseState == "read" && projectState == "read" && workerState == "read"
				if ready.NeedsReview == merges {
					t.Errorf("%s: needs review %v, proposes %q", state, ready.NeedsReview, ready.ProposedContent)
				}
			}
		}
	}
}
