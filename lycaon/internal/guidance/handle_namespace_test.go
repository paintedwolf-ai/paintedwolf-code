package guidance_test

import (
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
)

// TestHandleShapedTagsNeverReachTheReader ranges over every evidence kind, every
// snake_case tool name and generated snake_case names: a bracketed tag in that
// namespace is a citation or a damaged node, never text a note or reply shows.
// Single-word names outside the catalogs keep their prose meaning.
func TestHandleShapedTagsNeverReachTheReader(t *testing.T) {
	t.Parallel()
	binding, err := evidence.LoadBinding()
	if err != nil {
		t.Fatalf("load evidence binding: %v", err)
	}
	vocabulary := map[string]bool{}
	for kind := range binding.KindShapeMap() {
		vocabulary[kind] = true
	}
	for _, tool := range binding.DeclaredToolNames() {
		vocabulary[tool] = true
	}
	rng := rand.New(rand.NewPCG(20261208, 7))
	claimed := []string{}
	for name := range vocabulary {
		if binding.KindShape(name) != "" || strings.Contains(name, "_") {
			claimed = append(claimed, name)
		}
	}
	var prose []string
	for range 48 {
		claimed = append(claimed, generatedName(rng, 2+rng.IntN(2)))
		if word := generatedName(rng, 1); !vocabulary[word] {
			prose = append(prose, word)
		}
	}
	suffixes := []string{"compact", "tracker-build", "x", "3", "12"}
	ledger := midTurnLedger()
	for _, name := range claimed {
		for _, suffix := range suffixes {
			tag := name + "#" + suffix
			text := "Progress is steady [" + tag + "]."
			if shown := presentedReply(text, ledger.Ledger); strings.Contains(shown, tag) {
				t.Errorf("reply %q presented as %q", text, shown)
			}
			audit := guidance.AuditMidTurnNote(guidance.MidTurnNoteInput{Text: text, SurfaceID: "implement_routing", Evidence: ledger, CitationsRequired: true})
			if strings.Contains(audit.Content, tag) {
				t.Errorf("note %q presented as %q", text, audit.Content)
			}
			if _, held := ledger.Ledger.Handles[tag]; !held && audit.Outcome == guidance.MidTurnPublish {
				t.Errorf("note %q published without a held handle", text)
			}
		}
	}
	empty := guidance.CloseoutEvidence{Ledger: evidence.InitLedger()}
	for _, name := range prose {
		for _, suffix := range suffixes {
			text := "See [" + name + "#" + suffix + "] for the earlier discussion."
			audit := guidance.AuditMidTurnNote(guidance.MidTurnNoteInput{Text: text, SurfaceID: "implement_routing", Evidence: empty})
			if audit.Outcome != guidance.MidTurnPublish || audit.Content != text {
				t.Errorf("prose note %q: outcome %v, content %q", text, audit.Outcome, audit.Content)
			}
		}
	}
}

func presentedReply(text string, ledger evidence.Ledger) string {
	draft := guidance.ParseCloseoutDraft(text, guidance.DraftParseOptions(evidence.CitationRoots{}, ledger))
	resolved := guidance.ResolveDraftCitations(evidence.CitationRoots{}, "implement_synthesis", draft, guidance.CloseoutEvidence{Ledger: ledger}, nil)
	return guidance.PresentCloseoutMarkdown(draft, resolved)
}

func generatedName(rng *rand.Rand, words int) string {
	const letters = "abcdefghijklmnopqrstuvwxyz"
	parts := make([]string, words)
	for i := range parts {
		var b strings.Builder
		for range 3 + rng.IntN(6) {
			b.WriteByte(letters[rng.IntN(len(letters))])
		}
		parts[i] = b.String()
	}
	return strings.Join(parts, "_")
}
