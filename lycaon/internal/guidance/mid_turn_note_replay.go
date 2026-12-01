package guidance

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/pkg/api"
)

// MissingNoteHandle identifies stored notes whose binding has lost its inline label.
func MissingNoteHandle(note api.Message) bool {
	return note.Kind == api.MessageKindAgentNote && note.Grounding != nil && note.Grounding.Traced &&
		note.HostSecretRedaction == nil && slices.ContainsFunc(note.Grounding.CitedEvidence, func(c api.CitationGroundingCitedEvidence) bool {
		return c.Handle != "" && presentablePath(c.Path) == "" && !strings.Contains(note.Content, c.Handle) &&
			(c.Verdict == api.CitationVerdictMatched || c.Verdict == api.CitationVerdictTraced)
	})
}

// ReplayNoteHandles substitutes only saved bindings in the exact screened carrier
// whose old rendition reproduces the stored note. Ambiguous revisions stay as stored.
func ReplayNoteHandles(note, carrier api.Message) string {
	if carrier.Role != api.MessageRoleAssistant || len(carrier.ToolCalls) == 0 || carrier.HostSecretRedaction != nil ||
		note.ID != api.MidTurnNoteID(carrier.ID) || !MissingNoteHandle(note) {
		return note.Content
	}
	draft := ParseCloseoutDraft(hostmarker.StripParrotedTransportMarkers(carrier.Content), midTurnStructuralOptions())
	if len(draft.Issues) != 0 {
		return note.Content
	}
	var resolved DraftCitationResolution
	for _, o := range draft.Parsed.Occurrences {
		r := OccurrenceResolution{OccurrenceIndex: o.Index, Kind: o.Kind, Outcome: CitationGrounded}
		switch o.Kind {
		case citationmd.KindCitation, citationmd.KindWorkspaceLink:
			i := slices.IndexFunc(note.Grounding.CitedEvidence, func(c api.CitationGroundingCitedEvidence) bool {
				return (c.Verdict == api.CitationVerdictMatched || c.Verdict == api.CitationVerdictTraced) &&
					(o.Citation.Handle != "" && o.Citation.Handle == c.Handle || o.Citation.Path != "" && o.Citation.Path == c.Path) &&
					o.Citation.Line == c.Line && o.Citation.EndLine == c.EndLine
			})
			if i < 0 {
				return note.Content
			}
			c := note.Grounding.CitedEvidence[i]
			r.Resolution = evidence.Resolution{Handle: c.Handle, Path: c.Path, Line: c.Line, EndLine: c.EndLine, Excerpt: c.Excerpt}
		case citationmd.KindWebLink:
			if !slices.Contains(note.Grounding.CitedURLs, o.Link.Destination) {
				return note.Content
			}
			r.ObservedURL = o.Link.Destination
		case citationmd.KindArtifact:
			if !slices.Contains(note.ArtifactIDs, o.Artifact) {
				return note.Content
			}
		case citationmd.KindVerify, citationmd.KindRepair:
			return note.Content
		}
		resolved.Occurrences = append(resolved.Occurrences, r)
	}
	if strings.TrimSpace(PresentCloseoutMarkdown(draft, resolved)) != note.Content {
		return note.Content
	}
	return strings.TrimSpace(presentDraft(draft, resolved, true))
}
