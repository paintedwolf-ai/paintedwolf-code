package worker

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolrejection"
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
	summary := digestSummaryForConflict(c, api.WorkerPromoteConflictTierLineShift)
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
				conf := checkpoint.PromotionConflict{Kind: checkpoint.ConflictContentOverlap, Message: "both changed", Base: baseCapture}
				prim := promotePrimarySnapshot{content: []byte(project), exists: true}
				conf.TargetObservation.Kind = layeredfs.EntryRegular
				switch projectState {
				case "unread":
					prim = promotePrimarySnapshot{unread: true}
				case "opaque":
					prim.content = []byte("c\x00d")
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
				case "encoded":
					conf.WorkerFinal.SHA256 = blob("\xef\xbb\xbf" + worker)
				case "opaque":
					conf.WorkerFinal.SHA256 = blob("e\x00f")
				case "large":
					conf.WorkerFinal.SHA256 = blob(large)
				}
				got := convertCheckpointConflict(store, prim, conf, "f")
				state := baseState + " base, " + projectState + " project, " + workerState + " worker"

				unread := baseState == "unread" || projectState == "unread" || workerState == "unread"
				if (got.Reason == promoteReasonUnreadable) != unread {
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
				want := readyChoice("")
				switch {
				case unread:
					want = readyChoiceUnread
				case baseState == "large" || projectState == "large" || workerState == "large":
					want = readyChoiceLarge
				case opaque:
					want = readyChoiceOpaque
				}
				if got.omitted != want {
					t.Errorf("%s: omitted %v want %v", state, got.omitted, want)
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
				if !ready.NeedsReview || ready.ProposedContent != "" || ready.ProposedReconciled {
					t.Errorf("%s: needs review %v, proposes %q (%v)", state, ready.NeedsReview, ready.ProposedContent, ready.ProposedReconciled)
				}
			}
		}
	}
}

func TestWholeFileChoicesLandReviewedBytes(t *testing.T) {
	const worker = "worker change\n"
	for reason, project := range map[readyChoice]string{
		readyChoiceLarge:  strings.Repeat("p", promoteConflictMaxFileBytes+1),
		readyChoiceOpaque: "p\x00p",
	} {
		actions := reason.actions()
		if len(actions) != 3 {
			t.Fatalf("%s actions %v", reason, actions)
		}
		for _, action := range actions {
			t.Run(string(reason)+"/"+string(action), func(t *testing.T) {
				r := newSharedFileResult(t, func(t *testing.T, file string) { writeProject(t, file, "base\n") }, workerWrites(worker), func(t *testing.T, file string) { writeProject(t, file, project) })
				_, err := r.service.PreviewForSession(t.Context(), "parent", r.jobID, PromoteDetailHunks, nil)
				testutil.FailErr(t, "preview", err)
				promote := func(res api.WorkerPromoteResolution) error {
					res.Path = sharedFile
					_, err := r.service.PromoteOverlay(t.Context(), "parent", r.jobID, api.PromoteOverlayInput{Resolutions: []api.WorkerPromoteResolution{res}})
					return err
				}
				err = promote(api.WorkerPromoteResolution{Action: api.WorkerPromoteResolutionActionKeepBoth, Content: "new text\n"})
				var reject *toolrejection.ToolReject
				if !errors.As(err, &reject) || reject.Code != policycode.OverlayPromoteResolutionsRequired || reject.Data["whole_file_count"] != 1 {
					t.Fatalf("unexpected refusal %#v", err)
				}
				if choices, _ := reject.Data[string(reason)+"_file_choices"].([]string); len(choices) != 1 {
					t.Fatalf("missing choices for %s: %v", reason, reject.Data)
				}
				testutil.FailErr(t, "land choice", promote(api.WorkerPromoteResolution{Action: action}))
				got, err := os.ReadFile(r.file)
				testutil.FailErr(t, "read landed file", err)
				want := project
				if action == api.WorkerPromoteResolutionActionKeepTheirs {
					want = worker
				}
				if string(got) != want {
					t.Fatalf("landed %d bytes, want %d", len(got), len(want))
				}
			})
		}
	}
}

func TestMixedWholeFileChoicesStayWithTheirPath(t *testing.T) {
	const other = "image.bin"
	const opaque = "p\x00p"
	checkpointPath := layeredfs.QualifiedPath{RootID: sharedPath.RootID, Rel: other}
	r := newSharedFileResult(t, func(t *testing.T, file string) {
		writeProject(t, file, "base\n")
		writeProject(t, filepath.Join(filepath.Dir(file), other), "base\n")
	}, func(t *testing.T, core *layeredfs.Core) {
		workerWrites("worker\n")(t, core)
		_, err := core.WriteFile(checkpointPath, []byte("worker\n"), 0644)
		testutil.FailErr(t, "edit second file", err)
	}, func(t *testing.T, file string) {
		writeProject(t, file, strings.Repeat("x", promoteConflictMaxFileBytes+1))
		writeProject(t, filepath.Join(filepath.Dir(file), other), opaque)
	})
	in := api.PromoteOverlayInput{Resolutions: []api.WorkerPromoteResolution{
		{Path: sharedFile, Content: "not reviewed"}, {Path: other, Content: "not reviewed"},
	}}
	_, err := r.service.PromoteOverlay(t.Context(), "parent", r.jobID, in)
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.OverlayPromoteResolutionsRequired || reject.Data["whole_file_count"] != 2 {
		t.Fatalf("expected both conflicts, got %#v", err)
	}
	for key, path := range map[string]string{"large_file_choices": sharedFile, "opaque_file_choices": other} {
		choices, _ := reject.Data[key].([]string)
		if len(choices) != 1 || !strings.Contains(choices[0], path) {
			t.Fatalf("%s = %v, want only %s", key, choices, path)
		}
	}
	in.Resolutions = []api.WorkerPromoteResolution{
		{Path: sharedFile, Action: api.WorkerPromoteResolutionActionKeepTheirs},
		{Path: other, Action: api.WorkerPromoteResolutionActionKeepOurs},
	}
	_, err = r.service.PromoteOverlay(t.Context(), "parent", r.jobID, in)
	testutil.FailErr(t, "land both choices", err)
	for path, want := range map[string]string{sharedFile: "worker\n", other: opaque} {
		got, err := os.ReadFile(filepath.Join(filepath.Dir(r.file), path))
		testutil.FailErr(t, "read landed version", err)
		if string(got) != want {
			t.Fatalf("landed %d bytes for %s, want %d", len(got), path, len(want))
		}
	}
}
