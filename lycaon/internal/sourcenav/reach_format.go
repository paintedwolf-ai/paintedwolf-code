package sourcenav

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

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

// fitBoundedNote returns the first candidate that is non-empty and fits within
// MaxNoteBytes UTF-8 bytes. If no candidate fits, it returns "" so the note is
// omitted rather than truncated mid-fact.
func fitBoundedNote(candidates ...string) string {
	return fitNoteBytes(MaxNoteBytes, candidates...)
}

// Leave room for the rendered policy code and the tool-result separator.
func fitReachNote(candidates ...string) string {
	return fitNoteBytes(MaxNoteBytes-48, candidates...)
}

func fitNoteBytes(limit int, candidates ...string) string {
	for _, c := range candidates {
		c = strings.TrimSpace(c)
		if c != "" && len(c) <= limit && utf8.ValidString(c) {
			return c
		}
	}
	return ""
}

// fit renders the full pair when it fits. Otherwise keep the primary
// selector verbatim so the delivered note can still settle this occurrence.
func (p PublishedReach) fit(render func(string) string) string {
	if p.Alternate != "" && p.Path != "" {
		if note := render(p.Path + " or " + p.Alternate); note != "" {
			return note
		}
	}
	return render(p.Path)
}
