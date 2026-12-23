package sourcenav

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
)

// ReachListInput holds the verified facts formatted into one atomic generation
// of a progressive reach list (@output/reach/<host-id>.txt).
type ReachListInput struct {
	Policy      string
	TargetPath  string
	TargetNames []string
	Result      navcapture.ReachResult
	AreaDir     string
	Directory   guidance.SourceNavDirectory
	// Declared holds the changed functions that TargetPath declares once, so
	// their path and name identify them.
	Declared []string
	Query    CallerQuery
}

// queries returns the commands that separate the callers of the changed
// functions from those of other functions with the same name.
func (in ReachListInput) queries() []string {
	if in.Query == nil {
		return nil
	}
	var out []string
	for _, name := range in.Result.Ambiguity.AmbiguousNames {
		if !slices.Contains(in.Declared, name) {
			continue
		}
		// A command that display escaping would change could not be run as shown.
		if query := in.Query(in.TargetPath, name); query != "" && sanitizeDisplay(query) == query {
			out = append(out, query)
		}
	}
	return out
}

// FormatReachList formats one immutable generation of a progressive reach list
// with coverage state, counts, optional area header, and escaped site rows.
func FormatReachList(in ReachListInput) string {
	var b strings.Builder
	cov := in.Result.Coverage
	state := "partial"
	if cov.Complete {
		state = "complete"
	}
	fmt.Fprintf(&b, "state: %s\n", state)
	fmt.Fprintf(&b, "family: %s\n", sanitizeDisplay(cov.LanguageFamily))
	if cov.ManifestEnumerated {
		fmt.Fprintf(&b, "files: analyzed=%d eligible=%d pending=%d skipped=%d\n",
			cov.AnalyzedFiles, cov.EligibleFiles, cov.PendingFiles, cov.SkippedFiles)
	} else {
		fmt.Fprintf(&b, "files: analyzed=%d skipped=%d\n", cov.AnalyzedFiles, cov.SkippedFiles)
	}
	fmt.Fprintf(&b, "matches: files=%d sites=%d\n", in.Result.DistinctFiles, in.Result.DistinctSites)
	if cov.PartialReason != "" {
		fmt.Fprintf(&b, "gap: %s\n", cov.PartialReason)
	}
	fmt.Fprintf(&b, "criterion: %s\n", in.Result.Ambiguity.MatchCriterion)
	for _, query := range in.queries() {
		fmt.Fprintf(&b, "callers: %s\n", query)
	}
	if in.AreaDir != "" {
		formatAreaHeader(&b, in)
	}
	for _, row := range in.Result.Rows {
		fmt.Fprintf(&b, "%s:%d %s\n", sanitizeDisplay(row.Path), row.Line, sanitizeDisplay(row.Name))
	}
	return b.String()
}

func formatAreaHeader(b *strings.Builder, in ReachListInput) {
	if in.Directory.Known {
		if in.Directory.Truncated {
			fmt.Fprintf(b, "area: %s direct_files=%d+ direct_dirs=%d+\n",
				sanitizeDisplay(in.AreaDir), in.Directory.Files, in.Directory.Dirs)
		} else {
			fmt.Fprintf(b, "area: %s direct_files=%d direct_dirs=%d\n",
				sanitizeDisplay(in.AreaDir), in.Directory.Files, in.Directory.Dirs)
		}
	} else {
		fmt.Fprintf(b, "area: %s\n", sanitizeDisplay(in.AreaDir))
	}
	if len(in.Directory.SampleNames) > 0 {
		clean := make([]string, 0, len(in.Directory.SampleNames))
		for _, n := range in.Directory.SampleNames {
			if s := sanitizeDisplay(n); s != "" {
				clean = append(clean, s)
			}
		}
		if len(clean) > 0 {
			fmt.Fprintf(b, "entries: %s\n", strings.Join(clean, ", "))
		}
	}
	if len(in.Directory.NearestGuides) > 0 {
		clean := make([]string, 0, len(in.Directory.NearestGuides))
		for _, g := range in.Directory.NearestGuides {
			if s := sanitizeDisplay(g); s != "" {
				clean = append(clean, s)
			}
		}
		if len(clean) > 0 {
			fmt.Fprintf(b, "guides: %s\n", strings.Join(clean, ", "))
		}
	}
	dirCounts := make(map[string]map[string]struct{})
	for _, row := range in.Result.Rows {
		dir := filepath.ToSlash(filepath.Dir(row.Path))
		if dirCounts[dir] == nil {
			dirCounts[dir] = make(map[string]struct{})
		}
		dirCounts[dir][row.Path] = struct{}{}
	}
	if len(dirCounts) > 0 {
		dirs := make([]string, 0, len(dirCounts))
		for d := range dirCounts {
			dirs = append(dirs, d)
		}
		sort.Strings(dirs)
		for _, d := range dirs {
			fmt.Fprintf(b, "external_dir: %s files=%d\n", sanitizeDisplay(d), len(dirCounts[d]))
		}
	}
}

// sanitizeDisplay escapes control characters, bidi/invisible format characters,
// line/paragraph separators, invalid UTF-8 bytes, and markdown backticks, and
// keeps valid whitespace.
func sanitizeDisplay(raw string) string {
	if raw == "" {
		return ""
	}
	safe := guidance.SanitizeInlineDisplayToken(raw)
	return strings.ReplaceAll(safe, "`", `\x60`)
}

// Each line is one complete alternative from the active pack. Render once
// per observation and verify each candidate against actual final OAR framing
// within available bytes (at most guidance.MaxSourceNavigationNoteBytes). Never truncate a fact or
// settle a missing primary selector.
func fitSummary(ctx context.Context, policyCode, ref string, data map[string]any, available int, primary string) string {
	if ctx.Err() != nil || available <= 0 {
		return ""
	}
	if available > guidance.MaxSourceNavigationNoteBytes {
		available = guidance.MaxSourceNavigationNoteBytes
	}
	block, err := guidance.RenderGuidance(ctx, ref, data)
	if err != nil || ctx.Err() != nil {
		return ""
	}
	for line := range strings.Lines(block) {
		candidate := strings.TrimSpace(line)
		if candidate == "" || !utf8.ValidString(candidate) || !strings.Contains(candidate, primary) {
			continue
		}
		framed, err := guidance.RenderPolicyCopy(ctx, policyCode, "warn", map[string]string{"what": candidate}, nil)
		if err != nil || ctx.Err() != nil {
			return ""
		}
		if len(framed) <= available && utf8.ValidString(framed) {
			return candidate
		}
	}
	return ""
}

// fit binds the rendered reach pointer and selects the first layout whose
// actual final OAR-framed delivery fits within available bytes.
func (p PublishedReach) fit(ctx context.Context, policyCode, ref string, data map[string]any, available int, layouts ...map[string]any) string {
	data["pointer"] = p.Path
	data["options"] = layouts
	return fitSummary(ctx, policyCode, ref, data, available, p.Path)
}
