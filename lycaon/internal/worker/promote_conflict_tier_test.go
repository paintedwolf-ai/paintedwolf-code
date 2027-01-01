package worker

import (
	"bytes"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestClassifyConflictTierLineShiftAfterSiblingDrift(t *testing.T) {
	base := strings.Repeat("line\n", 200)
	primary := base + "sibling insert\n"
	branch := base + "overlay insert\n"
	_, sections, clean := checkpoint.MergeLines([]byte(base), []byte(primary), []byte(branch))
	if clean || len(sections) == 0 {
		t.Fatal("expected conflict")
	}
	hunks := conflictSectionsToHunks(sections)
	for i := 0; i < 20; i++ {
		hunks = append(hunks, api.WorkerMergeHunk{StartLine: i * 5, EndLine: i*5 + 2, Primary: "p", Branch: "b"})
	}
	tier := ClassifyConflictTier(PromoteConflict{
		Base: base, Primary: primary, Branch: branch, Hunks: hunks,
	})
	if tier != api.WorkerPromoteConflictTierLineShift {
		t.Fatalf("tier = %q want line_shift", tier)
	}
}

func TestClassifyConflictTierOverlappingEditFewHunks(t *testing.T) {
	base := "a\nb\nc\n"
	primary := "a\nB\nC\n"
	branch := "a\nb\nC changed\n"
	_, sections, clean := checkpoint.MergeLines([]byte(base), []byte(primary), []byte(branch))
	if clean || len(sections) == 0 {
		t.Fatal("expected conflict")
	}
	hunks := conflictSectionsToHunks(sections)
	if len(hunks) > tooloutput.PromoteHighConflictHunkThreshold {
		t.Fatalf("hunks = %d", len(hunks))
	}
	tier := ClassifyConflictTier(PromoteConflict{
		Base: base, Primary: primary, Branch: branch, Hunks: hunks,
	})
	if tier != api.WorkerPromoteConflictTierOverlappingEdit {
		t.Fatalf("tier = %q want overlapping_edit", tier)
	}
}

func TestDigestSummaryForConflictPrefersBranchDeltaOnLineShift(t *testing.T) {
	c := PromoteConflict{
		Primary: "a\nb\n",
		Branch:  "a\nb\n+ new line\n",
		Hunks:   make([]api.WorkerMergeHunk, 15),
	}
	summary := digestSummaryForConflict(c, api.WorkerPromoteConflictTierLineShift, nil)
	if len(summary) == 0 || !strings.Contains(summary[0], "+") {
		t.Fatalf("summary = %v", summary)
	}
}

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
		"opaque": {Kind: layeredfs.EntryRegular, SHA256: blob("a\x00b")},
		"none":   {},
		"link":   {Kind: layeredfs.EntrySymlink, LinkTarget: "elsewhere"},
	}
	for baseState, baseCapture := range bases {
		for _, projectState := range []string{"read", "unread", "large", "opaque", "absent", "link"} {
			for _, workerState := range []string{"read", "unread", "large", "opaque", "encoded", "absent"} {
				conf := checkpoint.PromotionConflict{Kind: checkpoint.ConflictContentOverlap, Cause: checkpoint.CauseEditsOverlap, Base: baseCapture}
				prim := promotePrimarySnapshot{content: checkpoint.HeldContent([]byte(project)), exists: true}
				conf.TargetObservation.Kind = layeredfs.EntryRegular
				switch projectState {
				case "unread":
					prim = promotePrimarySnapshot{unread: true}
				case "opaque":
					prim.content = checkpoint.HeldContent([]byte("c\x00d"))
				case "large":
					prim.content = checkpoint.HeldContent([]byte(large))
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
				case "encoded":
					conf.WorkerFinal.SHA256 = blob("\xef\xbb\xbf" + worker)
				case "opaque":
					conf.WorkerFinal.SHA256 = blob("e\x00f")
				case "large":
					conf.WorkerFinal.SHA256 = blob(large)
				}
				got := convertCheckpointConflict(store, prim, conf, "f", "")
				state := baseState + " base, " + projectState + " project, " + workerState + " worker"

				unread := baseState == "unread" || projectState == "unread" || workerState == "unread"
				if (got.Reason == api.WorkerPromoteReasonUnreadable) != unread {
					t.Errorf("%s: reason %q", state, got.Reason)
				}
				opaque := baseState == "opaque" || projectState == "opaque" || workerState == "opaque"
				if (got.Reason == api.WorkerPromoteReasonArtifact) != (opaque && !unread) {
					t.Errorf("%s: reason %q", state, got.Reason)
				}
				hidden := unread || opaque || baseState == "large" || projectState == "large" || workerState == "large"
				if workerState == "encoded" && projectState == "read" && !hidden && (got.Reason != api.WorkerPromoteReasonEncodingChanged || got.Branch != worker) {
					t.Errorf("%s: reason %q, branch %q", state, got.Reason, got.Branch)
				}
				if hidden && got.Base+got.Primary+got.Branch != "" {
					t.Errorf("%s: shows text beside a version it cannot show", state)
				}
				for side, sideState := range map[ConflictSide]string{sideBase: baseState, sideProject: projectState, sideWorker: workerState} {
					for cause, wantState := range map[checkpoint.ConflictCause]string{CauseSideUnreadable: "unread", CauseSideTooLarge: "large", CauseSideNotText: "opaque"} {
						if names := slices.Contains(got.why, conflictWhy{Cause: cause, Side: side}); names != (sideState == wantState) {
							t.Errorf("%s: %s %s in %+v", state, side, cause, got.why)
						}
					}
				}
				// The worker's change is told only against a base that is known.
				told := !hidden && workerState == "read" && (baseState == "read" || baseState == "absent")
				assessment := PromoteAssessment{Conflicts: []PromoteConflict{got}}
				for reader, delta := range map[string]string{
					"menu":          projectConflictForOutput(got, PromoteDetailFull, nil).BaseDelta,
					"saved preview": buildPromoteSpillResult(api.WorkerMergeResult{}, assessment).Conflicts[0].BaseDelta,
					"digest":        buildConflictDigest(assessment.Conflicts, [][]string{nil})[0].BaseDelta,
				} {
					if workerState == "read" && (delta != "") != told {
						t.Errorf("%s: %s tells the worker's change as %q", state, reader, delta)
					}
				}
				ready, _ := readyResolutionForConflict(got)
				if !ready.NeedsReview || ready.ProposedContent != "" || ready.ProposedReconciled {
					t.Errorf("%s: needs review %v, proposes %q (%v)", state, ready.NeedsReview, ready.ProposedContent, ready.ProposedReconciled)
				}
			}
		}
	}
}

// Every declared cause has a sentence of its own: at most one of them may be what the text falls back
// to. A cause that is not declared has none and is refused.
func TestEveryDeclaredCauseHasItsOwnSentence(t *testing.T) {
	fallback := map[string]bool{}
	for cause, sides := range DeclaredConflictCauses() {
		for _, side := range sides {
			facts := ConflictCauseFacts(cause, side, "other.go", "utf-16le")
			text, err := guidance.RenderGuidance(t.Context(), "enrich/overlay-conflict-cause", facts)
			testutil.FailErr(t, "render", err)
			facts["cause"] = "undeclared"
			other, err := guidance.RenderGuidance(t.Context(), "enrich/overlay-conflict-cause", facts)
			testutil.FailErr(t, "render the fallback", err)
			if text == other {
				fallback[string(cause)] = true
			}
		}
	}
	if len(fallback) > 1 {
		t.Errorf("causes %v share one sentence", slices.Sorted(maps.Keys(fallback)))
	}
	if text, err := (conflictWhy{Cause: "undeclared"}).text(t.Context()); err == nil {
		t.Errorf("an undeclared cause says %q", text)
	}
}

// What is added about the versions does not change what there is to choose.
func TestVersionNotesKeepTheChoice(t *testing.T) {
	notes := []conflictWhy{{Cause: CauseSideEncoding, Side: sideWorker, Encoding: "utf-16le"}, {Cause: CauseSideTooLarge, Side: sideBase}}
	for cause, want := range map[checkpoint.ConflictCause]readyChoice{
		checkpoint.CauseAttributesOverlap: readyChoiceAttributes,
		checkpoint.CauseLinkedFilesDiffer: readyChoiceLinked,
		checkpoint.CauseEditsOverlap:      readyChoiceOverlapping,
	} {
		for count := range len(notes) + 1 {
			c := PromoteConflict{Path: "f", Reason: api.WorkerPromoteReasonThreeWayUnresolved, why: append([]conflictWhy{{Cause: cause}}, notes[:count]...)}
			if _, got := readyResolutionForConflict(c); got != want {
				t.Errorf("%s with %d notes offers %q, want %q", cause, count, got, want)
			}
		}
	}
}

// Who changed a file decides whether it conflicts, whatever kind of content it
// has. Only two different changes need text, to be merged.
func TestWhoChangedAFileDecidesWhetherItConflicts(t *testing.T) {
	kinds := map[string]func(version string) []byte{
		"text":              func(version string) []byte { return []byte("version " + version + "\n") },
		"binary":            func(version string) []byte { return []byte("\x89PNG\x00\n" + version + "\n\xff") },
		"unknown encoding":  func(version string) []byte { return []byte("caf\xe9 " + version + "\n") },
		"text with a mark":  func(version string) []byte { return []byte("\xef\xbb\xbfversion " + version + "\n") },
		"larger than shown": func(version string) []byte { return []byte(strings.Repeat(version, promoteConflictMaxFileBytes+1)) },
	}
	for kind, content := range kinds {
		for _, base := range []string{"", "1"} {
			branch, storage := t.TempDir(), t.TempDir()
			if base != "" {
				testutil.FailErr(t, "write base", os.WriteFile(filepath.Join(branch, "f"), content(base), 0o644))
			}
			blobs := sourceblob.New(filepath.Join(storage, "blobs"))
			store := workspacebaseline.New(nil, blobs, filepath.Join(storage, "manifests"))
			saved, err := store.Capture(t.Context(), "job", workspacebaseline.Branch([]projectroot.RootRef{{ID: "root", Path: branch, IsPrimary: true}}, branch))
			testutil.FailErr(t, "capture baseline", err)
			baseline, err := workspacebaseline.Open(t.Context(), saved, blobs)
			testutil.FailErr(t, "open baseline", err)
			pinned := kind != "larger than shown" || base == ""
			for _, project := range []string{"", "1", "2"} {
				for _, worker := range []string{"", "1", "2", "3"} {
					state := kind + ": base " + base + ", project " + project + ", worker " + worker
					var held promotePrimarySnapshot
					if project != "" {
						held = promotePrimarySnapshot{exists: true, content: checkpoint.HeldContent(content(project)), mode: 0o644}
					}
					var left checkpoint.Content
					live := &liveLanding{mode: 0o644, worker: promotePrimarySnapshot{mode: 0o644}}
					if worker != "" {
						left = checkpoint.HeldContent(content(worker))
						live.worker = promotePrimarySnapshot{exists: true, content: left, mode: 0o644}
					}
					got := assessFileContent(t.Context(), "f", baseline, held, live, left, worker != "")

					lands := worker
					switch {
					case project == worker:
						if !got.noop {
							t.Errorf("%s: %+v, want nothing to do", state, got.conflict)
						}
						continue
					case pinned && project == base:
					case pinned && worker == base:
						lands = project
					default:
						if !got.isConflict || got.landed.SHA256 != "" {
							t.Errorf("%s: no conflict", state)
						}
						if text, err := got.conflict.whyText(t.Context()); err != nil || len(text) == 0 {
							t.Errorf("%s: causes %+v read %q: %v", state, got.conflict.why, text, err)
						}
						var want conflictWhy
						switch {
						case base == "":
							want.Cause = checkpoint.CauseBothAdded
						case !pinned && worker == "":
							want = conflictWhy{Cause: CauseBaseTooLarge, Side: sideWorker}
						case !pinned && project == "":
							want = conflictWhy{Cause: CauseBaseTooLarge, Side: sideProject}
						case !pinned:
							want.Cause = CauseBaseTooLarge
						case worker == "":
							want.Cause = checkpoint.CauseWorkerDeleted
						case project == "":
							want.Cause = checkpoint.CauseProjectDeleted
						case kind == "text", kind == "text with a mark":
							want.Cause = checkpoint.CauseEditsOverlap
						default:
							want.Cause = checkpoint.CauseBothChanged
						}
						if len(got.conflict.why) == 0 || got.conflict.why[0] != want {
							t.Errorf("%s: causes %+v, want %+v first", state, got.conflict.why, want)
						}
						continue
					}
					if got.isConflict {
						t.Errorf("%s: conflict %q, want %q to land", state, got.conflict.Reason, lands)
						continue
					}
					switch {
					case lands == "" && worker == "":
						if !got.isDelete {
							t.Errorf("%s: the deletion does not land", state)
						}
					case lands == "" || worker == "":
						if !got.noop {
							t.Errorf("%s: the project does not stay as it is", state)
						}
					case !bytes.Equal(got.landed.Body, content(lands)):
						t.Errorf("%s: other bytes land than %q", state, lands)
					}
				}
			}
			testutil.FailErr(t, "close baseline", baseline.Close())
		}
	}
}
