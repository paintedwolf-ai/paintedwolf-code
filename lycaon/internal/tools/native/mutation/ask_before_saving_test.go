package mutation

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestAskBeforeSavingUnsavedDraft(t *testing.T) {
	errRuleDenied := errors.New("rule denied file change")
	errPersonDeclined := errors.New("person declined file change")

	type fileKind struct {
		name      string
		initial   map[string]string
		diskText  string
		draftText string
	}
	fileKinds := []fileKind{
		{
			name:      "existing",
			initial:   map[string]string{"secret.txt": "saved disk text\n"},
			diskText:  "saved disk text\n",
			draftText: "saved disk text\naccepted unsaved draft\n",
		},
		{
			name:      "new",
			initial:   map[string]string{},
			diskText:  "",
			draftText: "brand new unsaved draft\n",
		},
	}

	type cmdCase struct {
		name   string
		argv   []string
		output string
	}
	cmds := []cmdCase{
		{name: "rm", argv: []string{"rm", "secret.txt"}},
		{name: "mv", argv: []string{"mv", "secret.txt", "moved.txt"}, output: "moved.txt"},
		{name: "gzip", argv: []string{"gzip", "secret.txt"}, output: "secret.txt.gz"},
	}

	outcomes := []string{"rule_denies", "person_declines", "person_agrees"}

	for _, cmd := range cmds {
		for _, fk := range fileKinds {
			for _, outcome := range outcomes {
				t.Run(cmd.name+"_"+fk.name+"_"+outcome, func(t *testing.T) {
					seed := fk.initial
					if fk.diskText == "" {
						seed = map[string]string{"secret.txt": "placeholder\n"}
					}
					h := newHarness(t, seed)
					svc, _ := wireRealEditorDocs(t, h)
					h.tc.Source.EditorDocuments = unsavedEditorAdapter{testEditorAdapter: testEditorAdapter{service: svc}}

					ctx := t.Context()
					doc, err := svc.Open(ctx, h.project, "secret.txt", h.project.Roots[0].ID, "", "window-1", nil)
					testutil.FailErr(t, "open secret.txt", err)
					updated, err := svc.ReplaceSnapshot(ctx, doc.ID, h.project.ID, editordoc.SnapshotReplacement{
						DocumentCommand: editordoc.DocumentCommand{
							ClientID:         "window-1",
							OperationID:      uuid.NewString(),
							ExpectedRevision: doc.Revision,
						},
						Content: fk.draftText,
						EOL:     "lf",
					})
					testutil.FailErr(t, "replace snapshot", err)
					if fk.diskText == "" {
						testutil.FailErr(t, "remove placeholder from disk", os.Remove(h.path("secret.txt")))
						testutil.FailErr(t, "observe absent on disk", svc.ObserveExternal(ctx, h.project, []editordoc.PathRef{{RootID: h.project.Roots[0].ID, Path: "secret.txt"}}))
						var ok bool
						updated, ok, err = svc.OpenText(ctx, h.project.ID, sourcebranch.Trunk, h.project.Roots[0].ID, "secret.txt")
						testutil.FailErr(t, "reload absent draft", err)
						if !ok || !updated.Absent {
							t.Fatalf("expected absent unsaved draft, got ok=%v absent=%v", ok, updated != nil && updated.Absent)
						}
					}
					if !updated.Dirty {
						t.Fatal("expected secret.txt draft to be dirty before command")
					}
					beforeRev := updated.Revision

					secretAbs := filepath.Clean(h.path("secret.txt"))
					var reviewedChanges []tools.FileChange
					outputExistedDuringReview := false
					askedForSecret := false

					h.tc.Files.FileChangeAsks = func(_ context.Context, change tools.FileChange) (bool, error) {
						touchesSecret := filepath.Clean(change.Path) == secretAbs || filepath.Clean(change.FromPath) == secretAbs
						if !touchesSecret {
							return false, nil
						}
						askedForSecret = true
						if outcome == "rule_denies" {
							return false, errRuleDenied
						}
						return true, nil
					}
					h.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
						if cmd.output != "" && !h.absent(cmd.output) {
							outputExistedDuringReview = true
						}
						reviewedChanges = append(reviewedChanges, changes...)
						for _, change := range changes {
							touchesSecret := filepath.Clean(change.Path) == secretAbs || filepath.Clean(change.FromPath) == secretAbs
							if !touchesSecret {
								continue
							}
							if outcome == "rule_denies" {
								return errRuleDenied
							}
							if outcome == "person_declines" {
								return errPersonDeclined
							}
						}
						return nil
					}

					r := h.run("", cmd.argv...)

					switch outcome {
					case "rule_denies", "person_declines":
						if r.err == nil {
							t.Fatalf("%v succeeded on %s, want refusal", cmd.argv, outcome)
						}
						if cmd.output != "" && !h.absent(cmd.output) {
							t.Fatalf("%v left %s on disk after %s", cmd.argv, cmd.output, outcome)
						}
						if fk.diskText == "" {
							if !h.absent("secret.txt") {
								t.Fatalf("%v materialized new unsaved secret.txt on disk after %s", cmd.argv, outcome)
							}
						} else {
							if got := h.read("secret.txt"); got != fk.diskText {
								t.Fatalf("disk secret.txt = %q after %s, want unchanged %q", got, outcome, fk.diskText)
							}
						}
						afterDoc, ok, err := svc.OpenText(ctx, h.project.ID, sourcebranch.Trunk, h.project.Roots[0].ID, "secret.txt")
						testutil.FailErr(t, "read draft after refusal", err)
						if !ok || !afterDoc.Dirty || afterDoc.Draft != fk.draftText || afterDoc.Revision != beforeRev {
							t.Fatalf("draft changed after %s: ok=%v dirty=%v rev=%d (want %d) text=%q (want %q)",
								outcome, ok, afterDoc.Dirty, afterDoc.Revision, beforeRev, afterDoc.Draft, fk.draftText)
						}
						if outcome == "person_declines" {
							if cmd.name == "gzip" && !askedForSecret {
								t.Fatalf("expected FileChangeAsks to inspect secret.txt")
							}
							if outputExistedDuringReview {
								t.Fatalf("%s existed on disk before person answered", cmd.output)
							}
							assertPreviewContainsDraft(t, reviewedChanges, fk.draftText)
						}

					case "person_agrees":
						if r.err != nil || r.result.Status != 0 {
							t.Fatalf("%v failed after person agreed: status=%d err=%v stderr=%q", cmd.argv, r.result.Status, r.err, r.stderr)
						}
						if outputExistedDuringReview {
							t.Fatalf("%s existed on disk before person answered", cmd.output)
						}
						assertPreviewContainsDraft(t, reviewedChanges, fk.draftText)
						if !h.absent("secret.txt") {
							t.Fatalf("%v left secret.txt on disk after person agreed", cmd.argv)
						}
						switch cmd.name {
						case "mv":
							if got := h.read("moved.txt"); got != fk.draftText {
								t.Fatalf("moved.txt = %q, want accepted draft %q", got, fk.draftText)
							}
						case "gzip":
							raw, err := os.ReadFile(h.path("secret.txt.gz"))
							testutil.FailErr(t, "read secret.txt.gz", err)
							if got := gunzipString(t, raw); got != fk.draftText {
								t.Fatalf("gunzip(secret.txt.gz) = %q, want accepted draft %q", got, fk.draftText)
							}
						}
					}
				})
			}
		}
	}
}

func assertPreviewContainsDraft(t *testing.T, changes []tools.FileChange, draftText string) {
	t.Helper()
	want := strings.TrimSpace(draftText)
	for _, change := range changes {
		if strings.Contains(change.Preview.Before, want) || strings.Contains(change.Preview.After, want) {
			return
		}
	}
	t.Fatalf("review preview did not show accepted draft %q; changes=%+v", draftText, changes)
}
