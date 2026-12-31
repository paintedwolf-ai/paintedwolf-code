package workercompletion

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/pathglob"
)

// SuggestedPaths gives the worker scope precedence over the original file list.
func SuggestedPaths(task *api.WorkerTask) []string {
	if task == nil {
		return nil
	}
	if paths := task.EffectiveScope().Paths; len(paths) != 0 {
		return paths
	}
	return task.Files
}

// ChangedEntryKind classifies a changed path from its manifest entry, never
// from the shape of the path string.
type ChangedEntryKind string

const (
	ChangedEntryKindFile      ChangedEntryKind = "file"
	ChangedEntryKindDirectory ChangedEntryKind = "directory"
	ChangedEntryKindSymlink   ChangedEntryKind = "symlink"
)

// ParseChangedEntryKind refuses any value outside the declared kinds.
func ParseChangedEntryKind(raw string) (ChangedEntryKind, error) {
	switch kind := ChangedEntryKind(raw); kind {
	case ChangedEntryKindFile, ChangedEntryKindDirectory, ChangedEntryKindSymlink:
		return kind, nil
	default:
		return "", fmt.Errorf("unknown changed entry kind %q", raw)
	}
}

// ChangedEntry is one manifest entry reaching changed-path summarization.
type ChangedEntry struct {
	Path    string
	Kind    ChangedEntryKind
	Deleted bool
}

// Bounds for ChangedPathSummary and model-facing changed-path lists.
const (
	MaxChangedPathSample       = 24
	MaxChangedPathGroups       = 12
	MaxChangedPathSummaryBytes = 4096
)

// WithPathsRef attaches pathsRef and re-fits sample and groups if needed so the
// serialized ChangedPathSummary stays within MaxChangedPathSummaryBytes while
// preserving I3 exact accounting.
func WithPathsRef(s api.ChangedPathSummary, pathsRef string) api.ChangedPathSummary {
	cp := *s.Clone()
	cp.PathsRef = pathsRef
	fits := func(c api.ChangedPathSummary) bool {
		raw, err := json.Marshal(c)
		return err == nil && len(raw) <= MaxChangedPathSummaryBytes
	}
	if fits(cp) {
		return cp
	}
	for len(cp.Sample) > 0 && !fits(cp) {
		cp.Sample = cp.Sample[:len(cp.Sample)-1]
		cp.Omitted++
	}
	for len(cp.Groups) > 0 && !fits(cp) {
		last := cp.Groups[len(cp.Groups)-1]
		cp.Groups = cp.Groups[:len(cp.Groups)-1]
		cp.GroupsOmitted++
		cp.GroupsOmittedFiles += last.Files
	}
	return cp
}

// SummarizeChangedEntries computes the bounded summary of changed manifest entries.
// It is a pure function of entries (path, kind, deletion) and the job's suggested
// paths, and refuses an entry of unknown kind.
func SummarizeChangedEntries(entries []ChangedEntry, suggested []string) (api.ChangedPathSummary, error) {
	return SummarizeChangedEntriesUnder(entries, suggested, "")
}

// SummarizeChangedEntriesUnder computes the bounded summary of changed manifest entries,
// grouping files beneath folderPrefix by their next path segment.
func SummarizeChangedEntriesUnder(entries []ChangedEntry, suggested []string, folderPrefix string) (api.ChangedPathSummary, error) {
	cleaned, err := cleanChangedEntries(entries)
	if err != nil {
		return api.ChangedPathSummary{}, err
	}
	return summarizeEntries(cleaned, suggested, folderPrefix), nil
}

func summarizeEntries(cleaned []ChangedEntry, suggested []string, folderPrefix string) api.ChangedPathSummary {
	if len(cleaned) == 0 {
		return api.ChangedPathSummary{}
	}

	// Mark every proper ancestor directory that has at least one changed descendant.
	hasDescendant := make(map[string]struct{})
	for _, e := range cleaned {
		p := e.Path
		for {
			i := strings.LastIndexByte(p, '/')
			if i <= 0 {
				break
			}
			p = p[:i]
			if _, exists := hasDescendant[p]; exists {
				break
			}
			hasDescendant[p] = struct{}{}
		}
	}

	// Keep all non-directory entries and directory entries with no changed descendant.
	kept := make([]ChangedEntry, 0, len(cleaned))
	for _, e := range cleaned {
		if e.Kind == ChangedEntryKindDirectory {
			if _, has := hasDescendant[e.Path]; has {
				continue
			}
		}
		kept = append(kept, e)
	}
	if len(kept) == 0 {
		return api.ChangedPathSummary{}
	}

	inScopeFlags := make([]bool, len(kept))

	type groupAcc struct {
		segment  string
		files    int
		inScope  int
		firstIdx int
	}
	groupBySeg := make(map[string]*groupAcc)
	var groupList []*groupAcc

	files := 0
	deleted := 0
	directories := 0

	for idx, e := range kept {
		inScope := matchesSuggested(e.Path, suggested)
		inScopeFlags[idx] = inScope
		if e.Kind == ChangedEntryKindDirectory {
			directories++
			continue
		}
		files++
		if e.Deleted {
			deleted++
		}
		seg := firstPathSegmentUnder(e.Path, folderPrefix)
		acc, ok := groupBySeg[seg]
		if !ok {
			acc = &groupAcc{segment: seg, firstIdx: idx}
			groupBySeg[seg] = acc
			groupList = append(groupList, acc)
		}
		acc.files++
		if inScope {
			acc.inScope++
		}
	}

	// Order groups by file count descending, breaking ties by first occurrence in input.
	sort.Slice(groupList, func(i, j int) bool {
		if groupList[i].files != groupList[j].files {
			return groupList[i].files > groupList[j].files
		}
		return groupList[i].firstIdx < groupList[j].firstIdx
	})

	totalKept := files + directories
	summary := api.ChangedPathSummary{
		Files:              files,
		Deleted:            deleted,
		Directories:        directories,
		GroupsOmitted:      len(groupList),
		GroupsOmittedFiles: files,
		Omitted:            totalKept,
	}

	// Fill groups largest first while they fit in a quarter of the summary byte budget.
	groupBudget := MaxChangedPathSummaryBytes / 4
	for _, acc := range groupList {
		if len(summary.Groups) >= MaxChangedPathGroups {
			break
		}
		g := api.ChangedPathGroup{
			Segment: acc.segment,
			Files:   acc.files,
			InScope: acc.inScope,
		}
		candGroups := slices.Concat(summary.Groups, []api.ChangedPathGroup{g})
		rawGroups, err := json.Marshal(candGroups)
		if err != nil || len(rawGroups) > groupBudget {
			break
		}
		cand := summary
		cand.Groups = candGroups
		cand.GroupsOmitted = len(groupList) - len(candGroups)
		cand.GroupsOmittedFiles -= g.Files
		raw, err := json.Marshal(cand)
		if err != nil || len(raw) > MaxChangedPathSummaryBytes {
			break
		}
		summary = cand
	}

	// Build sample candidates: in-scope entries first in list order, then the rest in list order.
	candidates := make([]string, 0, len(kept))
	for i, e := range kept {
		if inScopeFlags[i] {
			candidates = append(candidates, e.Path)
		}
	}
	for i, e := range kept {
		if !inScopeFlags[i] {
			candidates = append(candidates, e.Path)
		}
	}

	curBytes := 2
	if curRaw, err := json.Marshal(summary); err == nil {
		curBytes = len(curRaw)
	}
	for _, p := range candidates {
		if len(summary.Sample) >= MaxChangedPathSample {
			break
		}
		// Fast reject when adding p cannot possibly fit even if omitted shrinks.
		if curBytes+len(p)-24 > MaxChangedPathSummaryBytes {
			continue
		}
		cand := summary
		cand.Sample = slices.Concat(summary.Sample, []string{p})
		cand.Omitted = totalKept - len(cand.Sample)
		raw, err := json.Marshal(cand)
		if err != nil || len(raw) > MaxChangedPathSummaryBytes {
			continue
		}
		summary = cand
		curBytes = len(raw)
	}

	return summary
}

func cleanChangedEntries(entries []ChangedEntry) ([]ChangedEntry, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(entries))
	out := make([]ChangedEntry, 0, len(entries))
	for _, e := range entries {
		if !e.hasPath() {
			continue
		}
		if _, dup := seen[e.Path]; dup {
			continue
		}
		seen[e.Path] = struct{}{}
		if _, err := ParseChangedEntryKind(string(e.Kind)); err != nil {
			return nil, fmt.Errorf("changed path %q: %w", e.Path, err)
		}
		out = append(out, e)
	}
	return out, nil
}

func (e ChangedEntry) hasPath() bool {
	return e.Path != "" && e.Path != "."
}

func firstPathSegment(p string) string {
	// The display prefix in ./@docs/a distinguishes a literal folder from an attached root.
	start := 0
	if strings.HasPrefix(p, "./") {
		start = len("./")
	}
	if i := strings.IndexByte(p[start:], '/'); i > 0 {
		return p[:start+i]
	}
	return "."
}

func firstPathSegmentUnder(p, folderPrefix string) string {
	if folderPrefix != "" && strings.HasPrefix(p, folderPrefix+"/") {
		return firstPathSegment(strings.TrimPrefix(p, folderPrefix+"/"))
	}
	return firstPathSegment(p)
}

// MatchesSuggestedPath reports whether p is covered by any suggested path pattern.
func MatchesSuggestedPath(p string, suggested []string) bool {
	return matchesSuggested(p, suggested)
}

func matchesSuggested(p string, suggested []string) bool {
	for _, pat := range suggested {
		if pathglob.Covers(pat, p) {
			return true
		}
	}
	return false
}

// EntryPaths projects the path list without inspecting the worker folder again.
func EntryPaths(entries []ChangedEntry) []string {
	var paths []string
	if len(entries) > 0 {
		paths = make([]string, 0, len(entries))
		for _, e := range entries {
			if e.hasPath() {
				paths = append(paths, e.Path)
			}
		}
	}
	return paths
}

// BuildWorkerCompletionProofWithEntries compiles host proof from child history
// and manifest entries, computing and storing the changed-path summary once.
// An entry of unknown kind leaves the proof dirty without a summary and returns
// the refusal.
func BuildWorkerCompletionProofWithEntries(
	ctx context.Context,
	childMessages []api.Message,
	entries []ChangedEntry,
	suggested []string,
	currentRevision SourceRevision,
) (WorkerCompletionProof, error) {
	proof := BuildWorkerCompletionProof(ctx, childMessages, currentRevision)
	proof.ChangedPaths = EntryPaths(entries)
	if len(entries) > 0 {
		summary, err := SummarizeChangedEntries(entries, suggested)
		if err != nil {
			proof.WorkspaceDirty = true
			return proof, err
		}
		if !summary.Empty() {
			proof.Changed = &summary
			proof.WorkspaceDirty = true
		}
	}
	return proof, nil
}

// EffectiveChangedSummary returns a copy of the stored changed-path summary,
// or nil when none is recorded.
func (p WorkerCompletionProof) EffectiveChangedSummary() *api.ChangedPathSummary {
	if p.Changed != nil && !p.Changed.Empty() {
		return p.Changed.Clone()
	}
	return nil
}

// FormatChangedPathSummaryLines renders totals, groups, and sample lines for the host digest.
func FormatChangedPathSummaryLines(s api.ChangedPathSummary) []string {
	if s.Empty() {
		return nil
	}
	lines := []string{
		fmt.Sprintf("- Changed: %d files, %d deleted, %d directories", s.Files, s.Deleted, s.Directories),
	}
	if len(s.Groups) > 0 || s.GroupsOmitted > 0 {
		parts := make([]string, 0, len(s.Groups)+1)
		for _, g := range s.Groups {
			parts = append(parts, fmt.Sprintf("%s (%d, %d in scope)", g.Segment, g.Files, g.InScope))
		}
		if s.GroupsOmitted > 0 {
			parts = append(parts, fmt.Sprintf("+%d more groups (%d files)", s.GroupsOmitted, s.GroupsOmittedFiles))
		}
		lines = append(lines, "- Changed groups: "+strings.Join(parts, ", "))
	}
	if len(s.Sample) > 0 {
		line := "- Changed sample: " + strings.Join(s.Sample, ", ")
		if s.Omitted > 0 {
			line += fmt.Sprintf(" (+%d more)", s.Omitted)
		}
		lines = append(lines, line)
	} else if s.Omitted > 0 {
		lines = append(lines, fmt.Sprintf("- Changed sample: (%d omitted)", s.Omitted))
	}
	return lines
}

// FormatChangedPathSummaryInline renders a single-line bounded summary for board orientation.
func FormatChangedPathSummaryInline(s api.ChangedPathSummary) string {
	if s.Empty() {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "changed: %d files", s.Files)
	if s.Deleted > 0 {
		fmt.Fprintf(&b, ", %d deleted", s.Deleted)
	}
	if s.Directories > 0 {
		fmt.Fprintf(&b, ", %d dirs", s.Directories)
	}
	if len(s.Groups) > 0 || s.GroupsOmitted > 0 {
		parts := make([]string, 0, len(s.Groups)+1)
		for _, g := range s.Groups {
			parts = append(parts, fmt.Sprintf("%s:%d", g.Segment, g.Files))
		}
		if s.GroupsOmitted > 0 {
			parts = append(parts, fmt.Sprintf("+%d groups", s.GroupsOmitted))
		}
		b.WriteString(" [")
		b.WriteString(strings.Join(parts, ", "))
		b.WriteByte(']')
	}
	if len(s.Sample) > 0 {
		b.WriteString(" ")
		b.WriteString(strings.Join(s.Sample, ", "))
	}
	if s.Omitted > 0 {
		fmt.Fprintf(&b, " (+%d)", s.Omitted)
	}
	return b.String()
}

// BoundReportFilesModified bounds a worker's self-reported files_modified list
// to MaxChangedPathSample and MaxChangedPathSummaryBytes without truncating paths.
func BoundReportFilesModified(paths []string, priorOmitted int) ([]string, int) {
	if priorOmitted < 0 {
		priorOmitted = 0
	}
	unique := normalizeReportStringList(paths, 0)
	if len(unique) == 0 {
		return nil, priorOmitted
	}
	type wire struct {
		FilesModified        []string `json:"files_modified,omitempty"`
		FilesModifiedOmitted int      `json:"files_modified_omitted,omitempty"`
	}
	kept := make([]string, 0, min(len(unique), MaxChangedPathSample))
	curBytes := 2 // "{}"
	for _, p := range unique {
		if len(kept) >= MaxChangedPathSample {
			break
		}
		if curBytes+len(p)-24 > MaxChangedPathSummaryBytes {
			continue
		}
		candKept := slices.Concat(kept, []string{p})
		candOmitted := priorOmitted + (len(unique) - len(candKept))
		raw, err := json.Marshal(wire{
			FilesModified:        candKept,
			FilesModifiedOmitted: candOmitted,
		})
		if err != nil || len(raw) > MaxChangedPathSummaryBytes {
			continue
		}
		kept = candKept
		curBytes = len(raw)
	}
	omitted := priorOmitted + (len(unique) - len(kept))
	if len(kept) == 0 {
		return nil, omitted
	}
	return kept, omitted
}
