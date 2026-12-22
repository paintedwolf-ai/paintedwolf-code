package sourcenav

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
)

// ReachListInput holds the verified facts formatted into one atomic generation
// of a progressive reach list (@output/reach/<host-id>.txt).
type ReachListInput struct {
	Policy          string
	TargetPath      string
	TargetNames     []string
	Result          navcapture.ReachResult
	AreaDir         string
	DirectFiles     int
	DirectDirs      int
	CountsKnown     bool
	CountsTruncated bool
	SampleNames     []string
	NearestGuides   []string
}

// FormatReachList formats one immutable generation of a progressive reach list
// with coverage state, counts, optional area header, and escaped site rows.
func FormatReachList(in ReachListInput) string {
	var b strings.Builder
	cov := in.Result.Coverage
	state := cov.State
	if state == "" {
		if cov.Complete {
			state = "complete"
		} else {
			state = "partial"
		}
	}
	fmt.Fprintf(&b, "state: %s\n", sanitizeDisplay(state))
	if cov.LanguageFamily != "" {
		fmt.Fprintf(&b, "family: %s role: %s\n", sanitizeDisplay(cov.LanguageFamily), sanitizeDisplay(string(cov.Role)))
	}
	if cov.ManifestEnumerated {
		fmt.Fprintf(&b, "files: analyzed=%d eligible=%d pending=%d skipped=%d\n",
			cov.AnalyzedFiles, cov.EligibleFiles, cov.PendingFiles, cov.SkippedFiles)
	} else {
		fmt.Fprintf(&b, "files: analyzed=%d skipped=%d\n", cov.AnalyzedFiles, cov.SkippedFiles)
	}
	fmt.Fprintf(&b, "matches: files=%d sites=%d\n", in.Result.DistinctFiles, in.Result.DistinctSites)
	if cov.PartialReason != "" {
		fmt.Fprintf(&b, "gap: %s\n", sanitizeDisplay(cov.PartialReason))
	}
	if in.Result.Ambiguity.MatchCriterion != "" {
		fmt.Fprintf(&b, "criterion: %s\n", sanitizeDisplay(in.Result.Ambiguity.MatchCriterion))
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
	if in.CountsKnown || in.DirectFiles > 0 || in.DirectDirs > 0 || in.CountsTruncated {
		if in.CountsTruncated {
			fmt.Fprintf(b, "area: %s direct_files=%d+ direct_dirs=%d+\n",
				sanitizeDisplay(in.AreaDir), in.DirectFiles, in.DirectDirs)
		} else {
			fmt.Fprintf(b, "area: %s direct_files=%d direct_dirs=%d\n",
				sanitizeDisplay(in.AreaDir), in.DirectFiles, in.DirectDirs)
		}
	} else {
		fmt.Fprintf(b, "area: %s\n", sanitizeDisplay(in.AreaDir))
	}
	if len(in.SampleNames) > 0 {
		clean := make([]string, 0, len(in.SampleNames))
		for _, n := range in.SampleNames {
			if s := sanitizeDisplay(n); s != "" {
				clean = append(clean, s)
			}
		}
		if len(clean) > 0 {
			fmt.Fprintf(b, "entries: %s\n", strings.Join(clean, ", "))
		}
	}
	if len(in.NearestGuides) > 0 {
		clean := make([]string, 0, len(in.NearestGuides))
		for _, g := range in.NearestGuides {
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
// line/paragraph separators, invalid UTF-8 bytes, and markdown backticks using
// CT12 inline display rules while preserving valid whitespace.
func sanitizeDisplay(raw string) string {
	if raw == "" {
		return ""
	}
	safe := guidance.SanitizeInlineDisplayToken(raw)
	return strings.ReplaceAll(safe, "`", `\x60`)
}

// Each line is one complete alternative from the active pack. Render once
// per observation and verify each candidate against actual final OAR framing
// within available bytes (at most MaxNoteBytes). Never truncate a fact or
// settle a missing primary selector.
func fitSummary(ctx context.Context, policyCode, ref string, data map[string]any, available int, primary string) string {
	if !foregroundActive(ctx) || available <= 0 {
		return ""
	}
	if available > MaxNoteBytes {
		available = MaxNoteBytes
	}
	block, err := guidance.RenderGuidance(ctx, ref, data)
	if err != nil || !foregroundActive(ctx) {
		return ""
	}
	for line := range strings.Lines(block) {
		candidate := strings.TrimSpace(line)
		if candidate == "" || !utf8.ValidString(candidate) || !strings.Contains(candidate, primary) {
			continue
		}
		framed, err := guidance.RenderPolicyCopy(ctx, policyCode, "warn", map[string]string{"what": candidate}, nil)
		if err != nil || !foregroundActive(ctx) {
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
