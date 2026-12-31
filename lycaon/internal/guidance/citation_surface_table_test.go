package guidance_test

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
)

type surfaceCitation struct {
	Handle  string
	Path    string
	Line    int
	Excerpt string
}

type surfaceVerdict struct {
	Applicable bool
	Grounded   bool
	Code       string
	// DeclaredDiffContract cites the documented contract line justifying a
	// surface-specific class difference when Applicable is true.
	DeclaredDiffContract string
}

type rawClaimOutcome struct {
	ParsedCitations int
	RefusalCode     string
}

type citationSurface struct {
	Name         string
	EvalCitation func(roots evidence.CitationRoots, ev evidence.Ledger, c surfaceCitation) surfaceVerdict
	EvalRawInput func(roots evidence.CitationRoots, ev evidence.Ledger, raw string) rawClaimOutcome
}

func formatMarkdownCitation(c surfaceCitation) string {
	var parts []string
	if c.Handle != "" {
		tok := c.Handle
		if c.Line > 0 && c.Path == "" {
			tok = fmt.Sprintf("%s:%d", tok, c.Line)
		}
		parts = append(parts, tok)
	}
	if c.Path != "" {
		tok := c.Path
		if c.Line > 0 {
			tok = fmt.Sprintf("%s:%d", tok, c.Line)
		}
		parts = append(parts, tok)
	}
	if c.Excerpt != "" {
		parts = append(parts, fmt.Sprintf("%q", c.Excerpt))
	}
	return "[" + strings.Join(parts, " ") + "]"
}

func formatFindingRef(c surfaceCitation) (string, bool) {
	// record_finding takes a single ref string (handle or path, optional line and excerpt).
	if c.Handle != "" && c.Path != "" {
		return "", false
	}
	base := c.Handle
	if base == "" {
		base = c.Path
	}
	if base == "" {
		return "", false
	}
	if c.Line > 0 {
		base = fmt.Sprintf("%s:%d", base, c.Line)
	}
	if c.Excerpt != "" {
		base = fmt.Sprintf("%s %q", base, c.Excerpt)
	}
	return base, true
}

func citationSurfaces() []citationSurface {
	return []citationSurface{
		coordinatorCloseoutCitationSurface(),
		midTurnNoteCitationSurface(),
		workerReportCitationSurface(),
		recordFindingCitationSurface(),
		submitVerdictCitationSurface(),
		workflowRunReportCitationSurface(),
		repairDirectiveCitationSurface(),
	}
}

// TestCitationSurfacesAgreeInvariant proves GB10 I1: for the same ledger and
// citation, every citation-accepting surface gives the same grounded or
// not-grounded class (first cases: W03-10, GB06-F1, V01-07, plus generated).
func TestCitationSurfacesAgreeInvariant(t *testing.T) {
	t.Parallel()
	roots := evidence.CitationRoots{ProjectDir: "/tmp/gb10-i1"}
	surfaces := citationSurfaces()

	obs, err := evidence.ConfirmNumberedWindow("src/app.go", "1\tpackage app\n2\tfunc Run() bool { return true }\n3\t", "resp-1", "deliv-1")
	testutil.FailErr(t, "ConfirmNumberedWindow", err)
	deliveredRec := obs.Record()
	deliveredRec.Handle = "read#1"
	deliveredLedger := evidence.AssembleLedger([]evidence.Record{deliveredRec})

	commandLedger := evidence.AssembleLedger([]evidence.Record{{
		Handle:     "command#1",
		Kind:       "command",
		Shape:      evidence.ShapeCommand,
		Fidelity:   evidence.FidelityOpaque,
		SourceTool: "command",
		Body:       []string{"status_code: 1", "FAIL: unit_x"},
	}})

	numberedPart := func(handle string, start int) evidence.Record {
		numbered := fmt.Sprintf("%d\tpart starts\n%d\tpart ends\n%d\t", start, start+1, start+2)
		part, err := evidence.ConfirmNumberedWindow("src/parts.go", numbered, "resp-"+handle, "deliv-"+handle)
		testutil.FailErr(t, "ConfirmNumberedWindow", err)
		rec := part.Record()
		rec.Handle = handle
		return rec
	}
	partsLedger := evidence.AssembleLedger([]evidence.Record{numberedPart("read#1", 1), numberedPart("read#2", 121)})

	first, second := t.TempDir(), t.TempDir()
	testutil.FailErr(t, "write a file of the second folder", os.WriteFile(filepath.Join(second, "guide.md"), []byte("# guide\n"), 0o600))
	attached := evidence.CitationRoots{ActiveRootID: "first", ProjectDir: first, Roots: []projectroot.RootRef{
		{ID: "first", Label: "first", Path: first, IsPrimary: true}, {ID: "second", Label: "second", Path: second},
	}}
	guide := evidence.Record{Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "guide.md", RootID: "second"}
	evidence.StampDisplayKeys(attached, &guide)

	type agreementCase struct {
		name         string
		roots        evidence.CitationRoots
		ev           evidence.Ledger
		cite         surfaceCitation
		wantGrounded bool
	}

	cases := []agreementCase{
		// First case W03-10: undelivered line 90 on a 3-line numbered delivery.
		{
			name:         "W03-10_undelivered_line_on_numbered_delivery",
			ev:           deliveredLedger,
			cite:         surfaceCitation{Path: "src/app.go", Line: 90},
			wantGrounded: false,
		},
		{
			name:         "W03-10_undelivered_line_with_handle_on_numbered_delivery",
			ev:           deliveredLedger,
			cite:         surfaceCitation{Handle: "read#1", Line: 90},
			wantGrounded: false,
		},
		// First case GB06-F1: path:line with fabricated excerpt.
		{
			name:         "GB06-F1_path_line_fabricated_excerpt",
			ev:           deliveredLedger,
			cite:         surfaceCitation{Path: "src/app.go", Line: 2, Excerpt: "func Fabricated()"},
			wantGrounded: false,
		},
		// First case V01-07: command handle with fabricated excerpt.
		{
			name:         "V01-07_command_handle_fabricated_excerpt",
			ev:           commandLedger,
			cite:         surfaceCitation{Handle: "command#1", Excerpt: "ALL TESTS PASSED"},
			wantGrounded: false,
		},
		// Positive controls: supported citations ground everywhere.
		{
			name:         "control_supported_path_line",
			ev:           deliveredLedger,
			cite:         surfaceCitation{Path: "src/app.go", Line: 2},
			wantGrounded: true,
		},
		{
			name:         "control_supported_handle_excerpt",
			ev:           commandLedger,
			cite:         surfaceCitation{Handle: "command#1", Excerpt: "FAIL: unit_x"},
			wantGrounded: true,
		},
		{
			name:         "control_unobserved_path_line",
			ev:           deliveredLedger,
			cite:         surfaceCitation{Path: "src/never_read.go", Line: 5},
			wantGrounded: false,
		},
		{
			name:         "control_unknown_handle",
			ev:           deliveredLedger,
			cite:         surfaceCitation{Handle: "read#99"},
			wantGrounded: false,
		},
	}

	// A path alone names a file: having observed any of it suffices, and nothing less.
	for name, tc := range map[string]struct {
		path string
		want bool
	}{
		"path_read_in_parts":    {"src/parts.go", true},
		"path_never_read":       {"src/never_read.go", false},
		"folder_of_a_read_path": {"src", false},
	} {
		cases = append(cases, agreementCase{name: name, ev: partsLedger, cite: surfaceCitation{Path: tc.path}, wantGrounded: tc.want})
	}

	for name, tc := range map[string]struct {
		path string
		want bool
	}{
		"path_of_an_attached_folder":     {"guide.md", true},
		"unread_path_of_attached_folder": {"other.md", false},
	} {
		cases = append(cases, agreementCase{name: name, roots: attached, ev: evidence.AssembleLedger([]evidence.Record{guide}), cite: surfaceCitation{Path: tc.path}, wantGrounded: tc.want})
	}

	// Deterministic generated cases over varied paths, lines, and excerpts.
	rng := rand.New(rand.NewPCG(20261127, 0x11))
	for i := range 10 {
		start := 1 + rng.IntN(20)
		end := start + 2
		path := fmt.Sprintf("internal/gen/s_%d.go", i)
		tok := fmt.Sprintf("val_%d_%x", i, rng.Uint32())
		numbered := fmt.Sprintf("%d\tpackage gen\n%d\tfunc Token_%s() {}\n%d\t", start, start+1, tok, end)
		genObs, err := evidence.ConfirmNumberedWindow(path, numbered, fmt.Sprintf("resp-%d", i), fmt.Sprintf("deliv-%d", i))
		testutil.FailErr(t, "ConfirmNumberedWindow", err)
		genRec := genObs.Record()
		genRec.Handle = "read#1"
		ev := evidence.AssembleLedger([]evidence.Record{genRec})
		cases = append(cases,
			agreementCase{
				name:         fmt.Sprintf("gen_%d_supported_excerpt", i),
				ev:           ev,
				cite:         surfaceCitation{Path: path, Line: start + 1, Excerpt: fmt.Sprintf("func Token_%s() {}", tok)},
				wantGrounded: true,
			},
			agreementCase{
				name:         fmt.Sprintf("gen_%d_out_of_range_line", i),
				ev:           ev,
				cite:         surfaceCitation{Path: path, Line: end + 25},
				wantGrounded: false,
			},
			agreementCase{
				name:         fmt.Sprintf("gen_%d_handle_contradicting_excerpt", i),
				ev:           ev,
				cite:         surfaceCitation{Handle: "read#1", Line: start + 1, Excerpt: "func WrongToken() {}"},
				wantGrounded: false,
			},
		)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			caseRoots := roots
			if len(tc.roots.Roots) > 0 {
				caseRoots = tc.roots
			}
			results := make(map[string]surfaceVerdict, len(surfaces))
			for _, surface := range surfaces {
				v := surface.EvalCitation(caseRoots, tc.ev, tc.cite)
				if !v.Applicable {
					continue
				}
				results[surface.Name] = v
				if v.Grounded != tc.wantGrounded && v.DeclaredDiffContract == "" {
					t.Errorf("surface %s grounded=%v (code=%q), want %v for citation %+v",
						surface.Name, v.Grounded, v.Code, tc.wantGrounded, tc.cite)
				}
			}
			// Cross-surface agreement check: every applicable surface without a
			// declared contract difference must agree on grounded class.
			var baselineName string
			var baselineGrounded bool
			for _, surface := range surfaces {
				v, ok := results[surface.Name]
				if !ok || v.DeclaredDiffContract != "" {
					continue
				}
				if baselineName == "" {
					baselineName, baselineGrounded = surface.Name, v.Grounded
					continue
				}
				if v.Grounded != baselineGrounded {
					t.Errorf("surface disagreement on %+v: %s grounded=%v (code=%q) vs %s grounded=%v",
						tc.cite, surface.Name, v.Grounded, v.Code, baselineName, baselineGrounded)
				}
			}
		})
	}
}
