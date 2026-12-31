package survey

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/logoutline"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/tools/native/toolkit"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/lycaon/lycaon/pkg/api"
)

type readOutlineSymbol struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	Line int    `json:"line"`
}

type readHighlight struct {
	Handle  string `json:"handle,omitempty"`
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Content string `json:"content"`
}

type readGlossLine struct {
	Label string `json:"label"`
}

type ReadResponse struct {
	Path              string                         `json:"path"`
	Mode              string                         `json:"mode"`
	Content           string                         `json:"content,omitempty"`
	Symbols           []readOutlineSymbol            `json:"symbols,omitempty"`
	Symbol            string                         `json:"symbol,omitempty"`
	Kind              string                         `json:"kind,omitempty"`
	Count             int                            `json:"count,omitempty"`
	Note              string                         `json:"note,omitempty"`
	Highlights        []readHighlight                `json:"highlights,omitempty"`
	Gloss             []readGlossLine                `json:"gloss,omitempty"`
	Selected          int                            `json:"selected,omitempty"`
	Total             int                            `json:"total,omitempty"`
	StartLine         int                            `json:"start_line,omitempty"`
	EndLine           int                            `json:"end_line,omitempty"`
	TotalLines        int                            `json:"total_lines"`
	Offset            int                            `json:"offset,omitempty"`
	Limit             int                            `json:"limit,omitempty"`
	Clamped           string                         `json:"clamped,omitempty"`
	Truncated         bool                           `json:"truncated"`
	NextOffset        *int                           `json:"next_offset,omitempty"`
	TruncationBanner  string                         `json:"truncation_banner,omitempty"`
	OutlineSource     string                         `json:"outline_source,omitempty"`
	OutlineKind       api.OutlineKind                `json:"outline_kind,omitempty"`
	Language          string                         `json:"language,omitempty"`
	LogDigest         *logoutline.Digest             `json:"log_digest,omitempty"`
	Parses            *bool                          `json:"parses,omitempty"`
	UnreadFromLine    int                            `json:"unread_from_line,omitempty"`
	Errors            []fileoutline.SyntaxDiagnostic `json:"errors,omitempty"`
	UnreadScripts     []int                          `json:"unread_scripts,omitempty"`
	ParseFailure      *tsparse.Failure               `json:"parse_failure,omitempty"`
	Diagnostics       *repomap.Diagnostics           `json:"diagnostics,omitempty"`
	SurveyRecommended bool                           `json:"survey_recommended,omitempty"`
}

// OutlineResponse is the outline presentation shared by the read tool and
// the outline command built-in. The outline's declared kind alone selects the
// form; a kind without its payload, or an unknown kind, is refused.
func OutlineResponse(path string, outline fileoutline.Result) (ReadResponse, error) {
	large := outline.TotalLines > readcaps.AutoOutlineThreshold
	resp := ReadResponse{
		Path:              path,
		Mode:              "outline",
		TotalLines:        outline.TotalLines,
		OutlineSource:     outline.Source,
		Language:          outline.Language,
		SurveyRecommended: large,
		OutlineKind:       outline.Kind,
	}
	switch outline.Kind {
	case api.OutlineKindSymbols:
		resp.Symbols = make([]readOutlineSymbol, 0, len(outline.Symbols))
		for _, sym := range outline.Symbols {
			resp.Symbols = append(resp.Symbols, readOutlineSymbol{Kind: sym.Kind, Name: sym.Name, Line: sym.Line})
		}
		resp.Parses = outline.Parses
		resp.UnreadFromLine = outline.FaultLine
		resp.Errors = outline.Errors
		resp.UnreadScripts = outline.UnreadScripts
		resp.Diagnostics = outline.Diagnostics
		resp.ParseFailure = outline.ParseFailure
		resp.TruncationBanner = toolkit.OutlineBanner(symbolOutlineSummary(path, outline, large))
	case api.OutlineKindLogDigest:
		if outline.LogDigest == nil {
			return ReadResponse{}, fmt.Errorf("outline %s: log digest kind without a digest", path)
		}
		resp.LogDigest = outline.LogDigest
		resp.OutlineSource = "log"
		resp.Language = ""
		resp.TruncationBanner = toolkit.OutlineBanner(fmt.Sprintf(
			"%d lines — log digest (format %s, %d/%d records parsed); for how/what summarize(path=%q); else survey facets then ranges at cluster anchors (not full-file paging)",
			outline.TotalLines,
			outline.LogDigest.Format,
			outline.LogDigest.ParsedCount,
			outline.LogDigest.RecordCount,
			path,
		))
	default:
		return ReadResponse{}, fmt.Errorf("outline %s: unknown outline kind %q", path, outline.Kind)
	}
	return resp, nil
}

func symbolOutlineSummary(path string, outline fileoutline.Result, large bool) string {
	var summary string
	switch {
	case large && len(outline.Symbols) > 0:
		summary = fmt.Sprintf(
			"%d lines — large file (outline only); symbols[] lists defs with line numbers. For how/what: summarize(path=%q). For edits: sed -n START,ENDp %s at known lines — not full-file paging",
			outline.TotalLines,
			path,
			path,
		)
	case large:
		summary = fmt.Sprintf(
			"%d lines — large file (outline only, no defs in symbols[]). For how/what: summarize(path=%q); else grep -n to anchor then sed -n START,ENDp %s (short files: cat %s once OK)",
			outline.TotalLines,
			path,
			path,
			path,
		)
	default:
		summary = fmt.Sprintf(
			"%d lines — requested outline; symbols[] lists available definitions. Use cat %s for the full short file",
			outline.TotalLines,
			path,
		)
	}
	if part := outline.ReadInPart(); part != "" {
		summary += "; " + part
	}
	if len(outline.Errors) > 0 {
		summary += fmt.Sprintf(" (%d syntax errors in errors[]; build/verify is authoritative)", len(outline.Errors))
	}
	return summary
}
