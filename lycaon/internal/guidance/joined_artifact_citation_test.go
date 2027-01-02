package guidance_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
)

func TestJoinedCallAndProductCitations(t *testing.T) {
	t.Parallel()

	const (
		cmdPic    = "ccf912b9-1111-4000-8000-000000000001"
		renderPic = "a1b2c3d4-2222-4000-8000-000000000002"
		snapPic   = "deadbeef-3333-4000-8000-000000000003"
		originPic = "98765432-4444-4000-8000-000000000004"
		samePfx1  = "ccf912b9-5555-4000-8000-000000000005"
	)

	roots := evidence.CitationRoots{ProjectDir: t.TempDir()}
	ev := guidance.CloseoutEvidence{
		Ledger: evidence.Ledger{
			Handles: map[string]evidence.Record{
				"command#31": {
					Handle:     "command#31",
					Kind:       "command",
					ArtifactID: cmdPic,
				},
				"command#32": {
					Handle: "command#32",
					Kind:   "command",
				},
				"render_view#2": {
					Handle:     "render_view#2",
					Kind:       "render_view",
					ArtifactID: renderPic,
				},
				"page_snapshot#1": {
					Handle:     "page_snapshot#1",
					Kind:       "page_snapshot",
					ArtifactID: snapPic,
				},
				"command#40": {
					Handle: "command#40",
					Kind:   "command",
				},
				"snapshot#41": {
					Handle:     "snapshot#41",
					Kind:       "snapshot",
					Origin:     evidence.Origin{Handle: "command#40"},
					ArtifactID: originPic,
				},
			},
			ByPath:       map[string][]string{},
			PathFidelity: map[string]string{},
		},
	}
	presentable := []string{cmdPic, renderPic, snapPic, originPic}

	t.Run("accepted joined forms preserve picture and strip citation cleanly", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name     string
			markdown string
			wantText string
			wantPic  string
		}{
			{
				name:     "command colon short id",
				markdown: "Screenshot captured — [command#31 artifact:ccf912b9].",
				wantText: "Screenshot captured.",
				wantPic:  cmdPic,
			},
			{
				name:     "command spaced short id",
				markdown: "Screenshot captured [command#31 artifact ccf912b9].",
				wantText: "Screenshot captured.",
				wantPic:  cmdPic,
			},
			{
				name:     "command bare artifact",
				markdown: "Screenshot captured [command#31 artifact].",
				wantText: "Screenshot captured.",
				wantPic:  cmdPic,
			},
			{
				name:     "render_view full uuid",
				markdown: "Rendered view [render_view#2 artifact:" + renderPic + "].",
				wantText: "Rendered view.",
				wantPic:  renderPic,
			},
			{
				name:     "page_snapshot bare artifact",
				markdown: "Snapshot ready [page_snapshot#1 artifact].",
				wantText: "Snapshot ready.",
				wantPic:  snapPic,
			},
			{
				name:     "product linked via Origin.Handle",
				markdown: "Output image [command#40 artifact:98765432].",
				wantText: "Output image.",
				wantPic:  originPic,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				draft := guidance.ParseCloseoutDraft(tc.markdown, guidance.DraftParseOptions(roots, ev.Ledger))
				if len(draft.Issues) > 0 {
					t.Fatalf("unexpected parse issues: %+v", draft.Issues)
				}
				resolved := guidance.ResolveDraftCitations(roots, "chat", draft, ev, presentable)
				if rejected := resolved.Rejected(); len(rejected) > 0 {
					t.Fatalf("unexpected rejections: %+v", rejected)
				}
				eval := guidance.EvaluateDraftCitations(draft, resolved)
				if eval.Code != "" {
					t.Fatalf("unexpected eval rejection %q: %+v", eval.Code, eval.Offenders)
				}
				report, _ := guidance.AssembleRetainedCloseout(roots, "chat", ev, draft, presentable, "", 0)
				if got := strings.TrimSpace(report.Synthesis); got != tc.wantText {
					t.Errorf("published synthesis = %q, want %q", got, tc.wantText)
				}
				if !slices.Equal(report.ArtifactIDs, []string{tc.wantPic}) {
					t.Errorf("published ArtifactIDs = %v, want [%s]", report.ArtifactIDs, tc.wantPic)
				}
			})
		}
	})

	t.Run("product of another call or missing product is refused", func(t *testing.T) {
		t.Parallel()
		for _, markdown := range []string{
			"Wrong call [command#31 artifact:" + renderPic + "].",
			"Wrong call short [command#31 artifact:a1b2c3d4].",
			"Nonexistent product [command#31 artifact:ffffffff].",
			"Call with no product [command#32 artifact].",
			"Call with no product id [command#32 artifact:ccf912b9].",
			"Unknown call [command#999 artifact:ccf912b9].",
		} {
			draft := guidance.ParseCloseoutDraft(markdown, guidance.DraftParseOptions(roots, ev.Ledger))
			resolved := guidance.ResolveDraftCitations(roots, "chat", draft, ev, presentable)
			if len(resolved.Rejected()) == 0 {
				t.Errorf("%q was accepted, want rejection", markdown)
			}
		}
	})

	t.Run("shortened id rejected when more than one picture of chat matches", func(t *testing.T) {
		t.Parallel()
		ambiguousPresentable := []string{cmdPic, samePfx1}
		shortDraft := guidance.ParseCloseoutDraft("Shown [command#31 artifact:ccf912b9].", guidance.DraftParseOptions(roots, ev.Ledger))
		shortResolved := guidance.ResolveDraftCitations(roots, "chat", shortDraft, ev, ambiguousPresentable)
		if len(shortResolved.Rejected()) == 0 {
			t.Fatalf("ambiguous shortened id was accepted when two chat pictures share prefix ccf912b9")
		}
		// Full id still resolves unambiguously and attaches the exact picture.
		fullDraft := guidance.ParseCloseoutDraft("Shown [command#31 artifact:"+cmdPic+"].", guidance.DraftParseOptions(roots, ev.Ledger))
		fullResolved := guidance.ResolveDraftCitations(roots, "chat", fullDraft, ev, ambiguousPresentable)
		if rejected := fullResolved.Rejected(); len(rejected) > 0 {
			t.Fatalf("full id rejected: %+v", rejected)
		}
		_, _, artifacts := guidance.AcceptedDraftReferences(fullDraft, fullResolved)
		if !slices.Equal(artifacts, []string{cmdPic}) {
			t.Fatalf("full id artifacts = %v, want [%s]", artifacts, cmdPic)
		}
	})
}
