package sourcenav

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
)

// ReachListInput holds the verified facts formatted into one atomic generation
// of a progressive reach list (@output/reach/<host-id>.txt).
type ReachListInput struct {
	prepared        *navcapture.PreparedCalls
	targets         []graph.CallTarget
	bindings        []targetEvidence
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
	if len(in.targets) > 0 {
		b.WriteString("selection: same_name\n")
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
	writeCallEvidence(&b, in)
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

// sanitizeDisplay removes control characters, line breaks, and framing
// metacharacters from untrusted source/path strings before rendering.
func sanitizeDisplay(raw string) string {
	if raw == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	prevSpace := false
	for _, r := range raw {
		if r == '\r' || r == '\n' || r == '\t' || unicode.IsControl(r) || r == '`' {
			if !prevSpace && b.Len() > 0 {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		if unicode.IsSpace(r) {
			if !prevSpace && b.Len() > 0 {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	return strings.TrimSpace(b.String())
}

// Each line is one complete alternative from the active pack. Render once
// per observation. Never truncate a fact or settle a missing primary selector.
func fitSummary(ctx context.Context, ref string, data map[string]any, limit int, primary string) string {
	if !ForegroundActive(ctx) {
		return ""
	}
	block, err := guidance.RenderGuidance(ctx, ref, data)
	if err != nil || !ForegroundActive(ctx) {
		return ""
	}
	for line := range strings.Lines(block) {
		candidate := strings.TrimSpace(line)
		if candidate != "" && len(candidate) <= limit && utf8.ValidString(candidate) && strings.Contains(candidate, primary) {
			return candidate
		}
	}
	return ""
}

// Try both selectors before falling back to just the primary. Leave room for
// the rendered policy code and tool-result separator.
func (p PublishedReach) fit(ctx context.Context, ref string, data map[string]any, layouts ...map[string]any) string {
	var options []map[string]any
	if p.Alternate != "" && p.Path != "" {
		for _, layout := range layouts {
			option := maps.Clone(layout)
			option["alternate"] = p.Alternate
			options = append(options, option)
		}
	}
	data["pointer"] = p.Path
	data["options"] = append(options, layouts...)
	return fitSummary(ctx, ref, data, MaxNoteBytes-48, p.Path)
}
