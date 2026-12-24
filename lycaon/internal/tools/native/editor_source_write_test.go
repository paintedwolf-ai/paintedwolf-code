package native

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

type shaUpdatingEditorDocuments struct {
	*fakeEditorDocuments
}

func (s *shaUpdatingEditorDocuments) ApplyAgentEdit(ctx context.Context, projectID string, edit tools.EditorDocumentEdit) (tools.EditorDocumentApplied, error) {
	applied, err := s.fakeEditorDocuments.ApplyAgentEdit(ctx, projectID, edit)
	if err != nil {
		return applied, err
	}
	applied.Document.SHA256 = textfile.SHA256([]byte(applied.Document.Text))
	if applied.Saved {
		applied.Document.BaseSHA256 = applied.Document.SHA256
	}
	return applied, nil
}

func TestSourceMutatingLandingDoorsRecordAuthenticWritesThroughDelivery(t *testing.T) {
	beforeText := "package pkg\nfunc Alpha() int { return 1 }\n"
	afterText := "package pkg\nfunc Alpha(n int) int { return n }\n"

	doors := []string{"disk_door", "editor_door", "pinned_editor_door"}
	for _, door := range doors {
		t.Run(door, func(t *testing.T) {
			rootDir := t.TempDir()
			relPath := "pkg/target.go"
			absPath := filepath.Join(rootDir, relPath)
			testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Dir(absPath), 0o755))
			testutil.FailErr(t, "seed target.go", os.WriteFile(absPath, []byte(beforeText), 0o644))

			beforeSHA := textfile.SHA256([]byte(beforeText))
			afterSHA := textfile.SHA256([]byte(afterText))
			rootRef := projectroot.RootRef{ID: "r1", Path: rootDir, IsPrimary: true}
			resolved := projectpaths.Resolved{
				Root:        rootRef,
				ScopeRel:    relPath,
				Abs:         absPath,
				DisplayPath: relPath,
			}

			out := &tools.ToolInvocationOut{}
			docs := &shaUpdatingEditorDocuments{fakeEditorDocuments: &fakeEditorDocuments{
				docs: map[string]*tools.EditorDocumentText{
					"r1/" + relPath: {
						ID:         "doc-1",
						RootID:     "r1",
						Path:       relPath,
						Revision:   1,
						Text:       beforeText,
						SHA256:     beforeSHA,
						BaseSHA256: beforeSHA,
						ReadWhole:  true,
					},
				},
			}}
			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{
					ProjectID:  "proj-doors",
					SessionID:  "sess-doors",
					ToolCallID: "call-" + door,
				},
				Invocation: tools.Invocation{ID: "inv-" + door},
				Source: tools.InvocationSource{
					Roots:               []projectroot.RootRef{rootRef},
					ActiveRootID:        "r1",
					SourceWorkspaceKind: api.SourceWorkspaceKindProject,
					EditorDocuments:     docs,
				},
				Effects: tools.InvocationEffects{Out: out},
			}

			switch door {
			case "disk_door":
				err := applyAgentFile(t.Context(), tctx, resolvedMutationTarget(resolved), []byte(afterText), []byte(beforeText), beforeSHA)
				testutil.FailErr(t, "disk door applyAgentFile", err)
			case "editor_door":
				ed := *docs.docs["r1/"+relPath]
				st := sourceview.Text{Content: beforeText, Editor: &ed}
				landed, err := landEditedText(t.Context(), tctx, "write", resolved, st, editorTextProposal{Authored: afterText, Reviewed: afterText})
				testutil.FailErr(t, "editor door landEditedText", err)
				if !landed.saved {
					t.Fatalf("expected saved editor landing, got %+v", landed)
				}
			case "pinned_editor_door":
				ed := *docs.docs["r1/"+relPath]
				st := sourceview.Text{Content: beforeText, Editor: &ed}
				pin := toolcontract.ExecutionRevision{
					RootID:           "r1",
					Path:             relPath,
					DocumentID:       ed.ID,
					DocumentRevision: ed.Revision,
					DiskSHA256:       beforeSHA,
				}
				landed, err := landPinnedText(t.Context(), tctx, resolved, st, WriteInput{Destination: pin}, afterText, "", func() error { return nil })
				testutil.FailErr(t, "pinned editor door landPinnedText", err)
				if !landed.saved {
					t.Fatalf("expected saved pinned editor landing, got %+v", landed)
				}
			}

			// Propagate through stage and program merge seams to prove delivery.
			stageOut := &tools.ToolInvocationOut{}
			stageOut.MergeChild(t.Context(), out, tools.MergeStageOK)
			programOut := &tools.ToolInvocationOut{}
			programOut.MergeChild(t.Context(), stageOut, tools.MergeProgram)

			writes := programOut.Facts.SourceNav.Writes
			if len(writes) != 1 {
				t.Fatalf("%s: delivered %d writes, want exactly 1: %+v", door, len(writes), writes)
			}
			w := writes[0]
			if w.RootID != "r1" || w.ViewID != "primary" || w.Path != relPath ||
				w.BeforeRevision != beforeSHA || w.AfterRevision != afterSHA ||
				string(w.BeforeBytes) != beforeText || string(w.AfterBytes) != afterText {
				t.Fatalf("%s: unexpected delivered write fact: %+v", door, w)
			}
		})
	}
}

func TestEditorSourceWriteRefusalsDiscardChainThroughDelivery(t *testing.T) {
	beforeText := "package pkg\nfunc Alpha() int { return 1 }\n"
	afterText := "package pkg\nfunc Alpha(n int) int { return n }\n"
	beforeSHA := textfile.SHA256([]byte(beforeText))
	afterSHA := textfile.SHA256([]byte(afterText))
	rootDir := t.TempDir()
	rootRef := projectroot.RootRef{ID: "r1", Path: rootDir, IsPrimary: true}
	resolved := projectpaths.Resolved{
		Root:        rootRef,
		ScopeRel:    "pkg/target.go",
		Abs:         filepath.Join(rootDir, "pkg/target.go"),
		DisplayPath: "pkg/target.go",
	}

	baseBefore := tools.EditorDocumentText{
		ID: "doc-1", RootID: "r1", Path: "pkg/target.go",
		Revision: 1, Text: beforeText, SHA256: beforeSHA, BaseSHA256: beforeSHA,
	}
	baseAfter := tools.EditorDocumentText{
		ID: "doc-1", RootID: "r1", Path: "pkg/target.go",
		Revision: 2, Text: afterText, SHA256: afterSHA, BaseSHA256: afterSHA,
	}
	basePreview := tools.EditorDocumentPreview{Before: baseBefore, AfterSHA256: afterSHA}

	workerBranch, err := sourcebranch.ForWorker("worker-1")
	testutil.FailErr(t, "ForWorker", err)
	cases := []struct {
		name         string
		branch       sourcebranch.ID
		mutate       func(preview *tools.EditorDocumentPreview, applied *tools.EditorDocumentApplied)
		external     bool
		wantRetained int
	}{
		{
			name:         "authorized_primary",
			branch:       sourcebranch.Trunk,
			wantRetained: 2, // prior seeded write + new authorized write
		},
		{
			name:   "held_version",
			branch: sourcebranch.Trunk,
			mutate: func(_ *tools.EditorDocumentPreview, a *tools.EditorDocumentApplied) {
				a.HeldVersionID = "held-1"
			},
			wantRetained: 0,
		},
		{
			name:   "dirty_draft",
			branch: sourcebranch.Trunk,
			mutate: func(_ *tools.EditorDocumentPreview, a *tools.EditorDocumentApplied) {
				a.Document.Dirty = true
			},
			wantRetained: 0,
		},
		{
			name:   "diverged_draft",
			branch: sourcebranch.Trunk,
			mutate: func(_ *tools.EditorDocumentPreview, a *tools.EditorDocumentApplied) {
				a.Document.Diverged = true
			},
			wantRetained: 0,
		},
		{
			name:         "worker_branch",
			branch:       workerBranch,
			wantRetained: 0,
		},
		{
			name:   "publication_error",
			branch: sourcebranch.Trunk,
			mutate: func(_ *tools.EditorDocumentPreview, a *tools.EditorDocumentApplied) {
				a.PublicationError = errors.New("disk locked")
			},
			wantRetained: 0,
		},
		{
			name:   "unsaved_draft",
			branch: sourcebranch.Trunk,
			mutate: func(_ *tools.EditorDocumentPreview, a *tools.EditorDocumentApplied) {
				a.Saved = false
			},
			wantRetained: 0,
		},
		{
			name:   "preview_sha_mismatch",
			branch: sourcebranch.Trunk,
			mutate: func(p *tools.EditorDocumentPreview, _ *tools.EditorDocumentApplied) {
				p.AfterSHA256 = "different-sha"
			},
			wantRetained: 0,
		},
		{
			name:         "external_root_ignored_without_discarding_prior",
			branch:       sourcebranch.Trunk,
			external:     true,
			wantRetained: 1, // prior in-root write remains intact
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := &tools.ToolInvocationOut{}
			out.RecordSourceWrite("prior-inv", guidance.SourceNavCommittedWrite{
				RootID: "r1", ViewID: "primary", Path: "pkg/prior.go",
				BeforeRevision: beforeSHA, AfterRevision: afterSHA,
				BeforeBytes: []byte(beforeText), AfterBytes: []byte(afterText),
			})
			tctx := tools.ToolContext{
				Identity:   tools.InvocationIdentity{ProjectID: "proj-refuse", SessionID: "sess-refuse", ToolCallID: "call-1"},
				Invocation: tools.Invocation{ID: "inv-refuse"},
				Source: tools.InvocationSource{
					Roots:               []projectroot.RootRef{rootRef},
					ActiveRootID:        "r1",
					ProjectSourceBranch: tc.branch,
				},
				Effects: tools.InvocationEffects{Out: out},
			}
			preview := basePreview
			applied := tools.EditorDocumentApplied{Saved: true, Document: baseAfter}
			if tc.mutate != nil {
				tc.mutate(&preview, &applied)
			}
			res := resolved
			res.External = tc.external
			recordReviewedSourceWrite(tctx, res, preview, applied)

			// Verify refusal/acceptance survives stage and program merges.
			program := &tools.ToolInvocationOut{}
			program.MergeChild(t.Context(), out, tools.MergeStageOK)
			delivered := &tools.ToolInvocationOut{}
			delivered.MergeChild(t.Context(), program, tools.MergeProgram)
			if got := len(delivered.Facts.SourceNav.Writes); got != tc.wantRetained {
				t.Fatalf("%s: delivered %d writes, want %d: %+v", tc.name, got, tc.wantRetained, delivered.Facts.SourceNav.Writes)
			}
		})
	}
}

// An editor holding an unsaved draft discards the chain through landEditedText.
func TestUnsavedEditorLandingDiscardsWriteChain(t *testing.T) {
	beforeText := "package pkg\nfunc Alpha() int { return 1 }\n"
	afterText := "package pkg\nfunc Alpha(n int) int { return n }\n"
	beforeSHA := textfile.SHA256([]byte(beforeText))
	afterSHA := textfile.SHA256([]byte(afterText))
	rootDir := t.TempDir()
	rootRef := projectroot.RootRef{ID: "r1", Path: rootDir, IsPrimary: true}
	resolved := projectpaths.Resolved{
		Root:        rootRef,
		ScopeRel:    "pkg/target.go",
		Abs:         filepath.Join(rootDir, "pkg/target.go"),
		DisplayPath: "pkg/target.go",
	}

	baseBefore := tools.EditorDocumentText{
		ID: "doc-1", RootID: "r1", Path: "pkg/target.go",
		Revision: 1, Text: beforeText, SHA256: beforeSHA, BaseSHA256: beforeSHA,
	}
	out := &tools.ToolInvocationOut{}
	out.RecordSourceWrite("prior-inv", guidance.SourceNavCommittedWrite{
		RootID: "r1", ViewID: "primary", Path: "pkg/prior.go",
		BeforeRevision: beforeSHA, AfterRevision: afterSHA,
		BeforeBytes: []byte(beforeText), AfterBytes: []byte(afterText),
	})
	docs := &fakeEditorDocuments{
		unsaved: true,
		docs:    map[string]*tools.EditorDocumentText{"r1/pkg/target.go": &baseBefore},
	}
	tctx := tools.ToolContext{
		Identity:   tools.InvocationIdentity{ProjectID: "proj-unsaved", SessionID: "sess-unsaved", ToolCallID: "call-unsaved"},
		Invocation: tools.Invocation{ID: "inv-unsaved"},
		Source: tools.InvocationSource{
			Roots:               []projectroot.RootRef{rootRef},
			ActiveRootID:        "r1",
			SourceWorkspaceKind: api.SourceWorkspaceKindProject,
			EditorDocuments:     docs,
		},
		Effects: tools.InvocationEffects{Out: out},
	}
	st := sourceview.Text{Content: beforeText, Editor: &baseBefore}
	landed, err := landEditedText(t.Context(), tctx, "write", resolved, st, editorTextProposal{Authored: afterText, Reviewed: afterText})
	testutil.FailErr(t, "landEditedText unsaved", err)
	if landed.saved {
		t.Fatal("expected unsaved editor landing")
	}
	if got := len(out.Facts.SourceNav.Writes); got != 0 {
		t.Fatalf("unsaved editor landing failed to discard write chain: got %d", got)
	}
}
