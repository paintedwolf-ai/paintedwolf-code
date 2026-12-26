package worker

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Each side that was not read or is too large is named as such, and none is shown
// as if it were an empty file.
func TestConflictMenuNamesWhatItCannotShow(t *testing.T) {
	store := openRecoveryCheckpointStore(t)
	blob := func(content string) string {
		sha, _, err := store.WriteBlobBytes([]byte(content))
		testutil.FailErr(t, "store version", err)
		return sha
	}
	lost := strings.Repeat("0", 64)
	large := strings.Repeat("x", promoteConflictMaxFileBytes+1)
	const base, project, worker = "a\nb\nc\nd\ne\n", "a\nx\nc\nd\ne\n", "a\nb\nc\ny\ne\n"
	bases := map[string]layeredfs.BaseCapture{
		"read":   {Kind: layeredfs.EntryRegular, SHA256: blob(base)},
		"absent": {Kind: layeredfs.EntryAbsent},
		"large":  {Kind: layeredfs.EntryRegular, SHA256: blob(large)},
		"unread": {Kind: layeredfs.EntryRegular, SHA256: lost},
		"none":   {},
		"link":   {Kind: layeredfs.EntrySymlink, LinkTarget: "elsewhere"},
	}
	for baseState, baseCapture := range bases {
		for _, projectState := range []string{"read", "unread", "large", "absent", "link"} {
			for _, workerState := range []string{"read", "unread", "large", "absent"} {
				conf := checkpoint.PromotionConflict{Kind: checkpoint.ConflictContentOverlap, Message: "both changed", Base: baseCapture}
				prim := promotePrimarySnapshot{content: []byte(project), exists: true}
				conf.TargetObservation.Kind = layeredfs.EntryRegular
				switch projectState {
				case "unread":
					prim = promotePrimarySnapshot{unread: true}
				case "large":
					prim.content = []byte(large)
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
				case "large":
					conf.WorkerFinal.SHA256 = blob(large)
				}
				got := convertCheckpointConflict(store, prim, conf, "f")
				state := baseState + " base, " + projectState + " project, " + workerState + " worker"

				unread := baseState == "unread" || projectState == "unread" || workerState == "unread"
				if (got.Reason == promoteReasonUnreadable) != unread {
					t.Errorf("%s: reason %q", state, got.Reason)
				}
				hidden := unread || baseState == "large" || projectState == "large" || workerState == "large"
				if hidden && got.Base+got.Primary+got.Branch != "" {
					t.Errorf("%s: shows text beside a version it cannot show", state)
				}
				for side, sideState := range map[string]string{"base": baseState, "project": projectState, "worker": workerState} {
					for listed, wantState := range map[string]string{"could not read: ": "unread", "too large to show: ": "large"} {
						names := slices.ContainsFunc(got.Summary, func(line string) bool {
							list, ok := strings.CutPrefix(line, listed)
							return ok && slices.Contains(strings.Split(list, ", "), side)
						})
						if names != (sideState == wantState) {
							t.Errorf("%s: %q in %q", state, listed+side, got.Summary)
						}
					}
				}
				// The worker's change is told only against a base that is known.
				told := !hidden && workerState == "read" && (baseState == "read" || baseState == "absent")
				assessment := PromoteAssessment{Conflicts: []PromoteConflict{got}}
				for reader, delta := range map[string]string{
					"menu":          projectConflictForOutput(got, PromoteDetailFull).BaseDelta,
					"saved preview": buildPromoteSpillResult(api.WorkerMergeResult{}, assessment).Conflicts[0].BaseDelta,
					"digest":        buildConflictDigest(assessment.Conflicts)[0].BaseDelta,
				} {
					if workerState == "read" && (delta != "") != told {
						t.Errorf("%s: %s tells the worker's change as %q", state, reader, delta)
					}
				}
				ready, _ := readyResolutionForConflict(got)
				if !ready.NeedsReview {
					t.Errorf("%s: a conflict needs no choice", state)
				}
			}
		}
	}
}
