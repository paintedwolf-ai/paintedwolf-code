package migrations

import (
	_ "embed"
	"encoding/json"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

//go:embed worker_change_summary_rules.go
var workerChangeSummaryRulesImplementation []byte

const (
	migratedMaxChangedPathSample       = 24
	migratedMaxChangedPathGroups       = 12
	migratedMaxChangedPathSummaryBytes = 4096
)

// Frozen wire shapes for the Revision 5 backfill. Isolated from live pkg/api
// types so future API evolution cannot silently alter historical migrations.
type migratedChangedPathGroup struct {
	Segment string `json:"segment"`
	Files   int    `json:"files"`
	InScope int    `json:"in_scope,omitempty"`
}

type migratedChangedPathSummary struct {
	Files              int                        `json:"files,omitempty"`
	Deleted            int                        `json:"deleted,omitempty"`
	Directories        int                        `json:"directories,omitempty"`
	Groups             []migratedChangedPathGroup `json:"groups,omitempty"`
	GroupsOmitted      int                        `json:"groups_omitted,omitempty"`
	GroupsOmittedFiles int                        `json:"groups_omitted_files,omitempty"`
	Sample             []string                   `json:"sample,omitempty"`
	Omitted            int                        `json:"omitted,omitempty"`
}

func (s migratedChangedPathSummary) empty() bool {
	return s.Files == 0 && s.Deleted == 0 && s.Directories == 0 &&
		len(s.Groups) == 0 && len(s.Sample) == 0 && s.Omitted == 0
}

func summarizeMigratedPaths(paths, suggested []string) migratedChangedPathSummary {
	seen := make(map[string]struct{}, len(paths))
	kept := make([]string, 0, len(paths))
	for _, raw := range paths {
		p := strings.TrimSpace(raw)
		for strings.HasPrefix(p, "./") {
			p = strings.TrimPrefix(p, "./")
		}
		p = strings.TrimRight(p, "/")
		if p == "" || p == "." {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		kept = append(kept, p)
	}
	if len(kept) == 0 {
		return migratedChangedPathSummary{}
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
	for idx, p := range kept {
		inScope := false
		for _, pat := range suggested {
			if migratedPathCovers(pat, p) {
				inScope = true
				break
			}
		}
		inScopeFlags[idx] = inScope
		seg := "."
		if i := strings.IndexByte(p, '/'); i > 0 {
			seg = p[:i]
		}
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
	sort.Slice(groupList, func(i, j int) bool {
		if groupList[i].files != groupList[j].files {
			return groupList[i].files > groupList[j].files
		}
		return groupList[i].firstIdx < groupList[j].firstIdx
	})
	summary := migratedChangedPathSummary{
		Files:              len(kept),
		GroupsOmitted:      len(groupList),
		GroupsOmittedFiles: len(kept),
		Omitted:            len(kept),
	}
	groupBudget := migratedMaxChangedPathSummaryBytes / 4
	for _, acc := range groupList {
		if len(summary.Groups) >= migratedMaxChangedPathGroups {
			break
		}
		g := migratedChangedPathGroup{Segment: acc.segment, Files: acc.files, InScope: acc.inScope}
		candGroups := slices.Concat(summary.Groups, []migratedChangedPathGroup{g})
		if rawGroups, err := json.Marshal(candGroups); err != nil || len(rawGroups) > groupBudget {
			break
		}
		cand := summary
		cand.Groups = candGroups
		cand.GroupsOmitted = len(groupList) - len(candGroups)
		cand.GroupsOmittedFiles -= g.Files
		if raw, err := json.Marshal(cand); err != nil || len(raw) > migratedMaxChangedPathSummaryBytes {
			break
		}
		summary = cand
	}
	candidates := make([]string, 0, len(kept))
	for i, p := range kept {
		if inScopeFlags[i] {
			candidates = append(candidates, p)
		}
	}
	for i, p := range kept {
		if !inScopeFlags[i] {
			candidates = append(candidates, p)
		}
	}
	curBytes := 2
	if curRaw, err := json.Marshal(summary); err == nil {
		curBytes = len(curRaw)
	}
	for _, p := range candidates {
		if len(summary.Sample) >= migratedMaxChangedPathSample {
			break
		}
		if curBytes+len(p)-24 > migratedMaxChangedPathSummaryBytes {
			continue
		}
		cand := summary
		cand.Sample = slices.Concat(summary.Sample, []string{p})
		cand.Omitted = len(kept) - len(cand.Sample)
		raw, err := json.Marshal(cand)
		if err != nil || len(raw) > migratedMaxChangedPathSummaryBytes {
			continue
		}
		summary = cand
		curBytes = len(raw)
	}
	return summary
}

// Frozen scope-coverage matcher isolated from live pkg/pathglob.
func migratedPathCovers(pattern, relPath string) bool {
	pattern = migratedNormalizePattern(pattern)
	relPath = migratedNormalizeRel(relPath)
	if pattern == "" || relPath == "" {
		return false
	}
	if pattern == "." {
		return true
	}
	if strings.ContainsAny(pattern, "*?[") {
		return migratedMatchGlob(pattern, relPath)
	}
	return relPath == pattern || strings.HasPrefix(relPath, pattern+"/")
}

func migratedNormalizeRel(value string) string {
	value = filepath.ToSlash(strings.TrimSpace(value))
	value = strings.TrimPrefix(value, "./")
	value = strings.Trim(value, "/")
	if value == "" || value == "." || value == ".." || strings.HasPrefix(value, "../") {
		return ""
	}
	return value
}

func migratedNormalizePattern(value string) string {
	value = filepath.ToSlash(strings.TrimSpace(value))
	if value == "." || value == "./" {
		return "."
	}
	value = strings.TrimPrefix(value, "./")
	value = strings.Trim(value, "/")
	if value == "" || value == ".." || strings.HasPrefix(value, "../") {
		return ""
	}
	return value
}

func migratedMatchGlob(pattern, relPath string) bool {
	pattern = filepath.ToSlash(strings.TrimSpace(pattern))
	relPath = filepath.ToSlash(strings.TrimSpace(relPath))
	if pattern == "" {
		return false
	}
	if pattern == "**" {
		return true
	}
	patSegs := strings.Split(pattern, "/")
	for i, seg := range patSegs {
		if seg != "**" {
			patSegs[i] = migratedTranslatePOSIXClass(seg)
		}
	}
	var pathSegs []string
	if relPath != "" {
		pathSegs = strings.Split(relPath, "/")
	}
	return migratedMatchSegments(patSegs, pathSegs)
}

func migratedMatchSegments(pattern, path []string) bool {
	if len(pattern) == 0 {
		return len(path) == 0
	}
	segment := pattern[0]
	if segment == "**" {
		if len(pattern) == 1 {
			return len(path) >= 1
		}
		for consumed := 0; consumed <= len(path); consumed++ {
			if migratedMatchSegments(pattern[1:], path[consumed:]) {
				return true
			}
		}
		return false
	}
	if len(path) == 0 {
		return false
	}
	ok, err := filepath.Match(segment, path[0])
	return err == nil && ok && migratedMatchSegments(pattern[1:], path[1:])
}

func migratedTranslatePOSIXClass(pattern string) string {
	if !strings.ContainsRune(pattern, '[') {
		return pattern
	}
	var out strings.Builder
	for i := 0; i < len(pattern); i++ {
		if pattern[i] == '\\' && i+1 < len(pattern) {
			out.WriteByte(pattern[i])
			i++
			out.WriteByte(pattern[i])
			continue
		}
		out.WriteByte(pattern[i])
		if pattern[i] == '[' && i+1 < len(pattern) && pattern[i+1] == '!' {
			i++
			out.WriteByte('^')
		}
	}
	return out.String()
}
