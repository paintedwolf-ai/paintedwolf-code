// Package plantasks parses and validates blueprint task blocks into planned
// execution legs without depending on higher-level workflow or guidance packages.
package plantasks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/pathglob"
)

const (
	tasksMarkerStart = "<!-- lycaon:tasks"
	tasksMarkerEnd   = "-->"
	defaultLegWorkID = "plan-1"
	maxWorkIDLen     = 64
	defaultAgentType = "implementer"
	defaultScopeMode = "write"
)

var defaultCriteria = []string{"job:complete", "summary:present"}

type rawTask struct {
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	Files     []string `json:"files"`
	DependsOn []string `json:"depends_on,omitempty"`
	Verify    []string `json:"verify"`
}

// LegSpec is one validated Blueprint task ready to reconcile into workerrecords.
type LegSpec struct {
	WorkID    string
	Title     string
	HasTitle  bool
	Default   bool
	Goal      string
	AgentType string
	ScopeMode string
	Files     []string
	DependsOn []string
	Verify    []string
	Criteria  []string
}

// GraphError reports why a Blueprint's task block cannot be planned. Task and
// Other name the task ids involved, when the reason concerns any. Field names
// the offending JSON key when Reason is "tasks_unknown_field".
type GraphError struct {
	Reason string
	Task   string
	Other  string
	Field  string
}

// ParseOptions controls strictness when parsing a blueprint tasks block.
type ParseOptions struct {
	// AllowUnknownFields permits extra JSON keys in already-approved plans so
	// plans under way do not stop when unknown-field rejection is enforced
	// before approval.
	AllowUnknownFields bool
}

func (e *GraphError) Error() string { return "blueprint tasks: " + e.Reason }

// Message returns a human-readable explanation of why the blueprint tasks block was refused.
func (e *GraphError) Message() string {
	if e == nil {
		return ""
	}
	return formatGraphError(e)
}

// ParseBlueprintLegs extracts and validates the task graph embedded in plan.
// A Blueprint with no task block produces one default implementation leg. A
// malformed block, an unknown field, a cycle, an unknown dependency or
// unordered tasks that write the same paths return a GraphError.
func ParseBlueprintLegs(plan *api.Blueprint, stripTitle func(string) string) ([]LegSpec, error) {
	legs, _, _, err := ParseBlueprintLegsWithOptions(plan, stripTitle, ParseOptions{})
	return legs, err
}

// ParseBlueprintLegsApproved parses an already-approved plan without rejecting
// unknown JSON fields so plans already under way continue uninterrupted.
func ParseBlueprintLegsApproved(plan *api.Blueprint, stripTitle func(string) string) ([]LegSpec, error) {
	legs, _, _, err := ParseBlueprintLegsWithOptions(plan, stripTitle, ParseOptions{AllowUnknownFields: true})
	return legs, err
}

// ParseBlueprintLegsWithOptions parses blueprint tasks with explicit options
// and returns the byte range [blockStart, blockEnd) of the read tasks block.
func ParseBlueprintLegsWithOptions(plan *api.Blueprint, stripTitle func(string) string, opts ParseOptions) ([]LegSpec, int, int, error) {
	var content, title string
	if plan != nil {
		content = plan.Content
		title = strings.TrimSpace(plan.Title)
	}
	cleanTitle := func(s string) string {
		if stripTitle != nil {
			return stripTitle(s)
		}
		return s
	}
	tasks, blockStart, blockEnd, hasMarker, err := extractStrictTasks(content, opts)
	if err != nil {
		return nil, blockStart, blockEnd, err
	}
	if !hasMarker || len(tasks) == 0 {
		brief := "Implement approved plan"
		if title != "" {
			brief = "Implement plan: " + cleanTitle(title)
		}
		return []LegSpec{{
			WorkID:    defaultLegWorkID,
			Title:     "Worker leg",
			HasTitle:  true,
			Default:   true,
			Goal:      brief,
			AgentType: defaultAgentType,
			ScopeMode: defaultScopeMode,
			Files:     []string{"**/*"},
			Criteria:  append([]string(nil), defaultCriteria...),
		}}, blockStart, blockEnd, nil
	}
	legs := make([]LegSpec, 0, len(tasks))
	for _, task := range tasks {
		id := task.ID
		trimmedID := strings.TrimSpace(id)
		if trimmedID == "" || trimmedID != id || utf8.RuneCountInString(id) > maxWorkIDLen {
			return nil, blockStart, blockEnd, &GraphError{Reason: "task_id_invalid", Task: id}
		}
		rawTitle := strings.TrimSpace(cleanTitle(task.Title))
		hasTitle := rawTitle != ""
		legTitle := rawTitle
		if legTitle == "" {
			legTitle = "Plan task"
		}
		files := CleanPaths(task.Files)
		verify := cleanVerify(task.Verify)
		brief := legTitle
		if len(files) > 0 {
			brief = fmt.Sprintf("%s (files: %s)", legTitle, strings.Join(files, ", "))
		}
		legs = append(legs, LegSpec{
			WorkID:    id,
			Title:     legTitle,
			HasTitle:  hasTitle,
			Goal:      brief,
			AgentType: defaultAgentType,
			ScopeMode: defaultScopeMode,
			Files:     files,
			DependsOn: append([]string(nil), task.DependsOn...),
			Verify:    verify,
			Criteria:  completionCriteria(task),
		})
	}
	if err := validateLegGraph(legs); err != nil {
		return nil, blockStart, blockEnd, err
	}
	return legs, blockStart, blockEnd, nil
}

// PopulateBlueprintTasks fills ContentDigest, DisplayContent, and either Tasks
// or TasksError on bp using ParseBlueprintLegsWithOptions over bp.Content.
func PopulateBlueprintTasks(bp *api.Blueprint, stripTitle func(string) string) {
	if bp == nil {
		return
	}
	sum := sha256.Sum256([]byte(bp.Content))
	bp.ContentDigest = hex.EncodeToString(sum[:])
	opts := ParseOptions{AllowUnknownFields: bp.Status == api.BlueprintStatusApproved}
	legs, blockStart, blockEnd, err := ParseBlueprintLegsWithOptions(bp, stripTitle, opts)
	display := stripTasksBlockRange(bp.Content, blockStart, blockEnd)
	bp.DisplayContent = &display
	if err != nil {
		bp.Tasks = nil
		var ge *GraphError
		if !errors.As(err, &ge) {
			bp.TasksError = &api.BlueprintTasksError{
				Reason:  "tasks_invalid",
				Message: err.Error(),
			}
			return
		}
		bp.TasksError = &api.BlueprintTasksError{
			Reason:    ge.Reason,
			Task:      ge.Task,
			OtherTask: ge.Other,
			Message:   ge.Message(),
		}
		return
	}
	bp.TasksError = nil
	out := make([]api.BlueprintTask, 0, len(legs))
	for _, leg := range legs {
		out = append(out, api.BlueprintTask{
			ID:        leg.WorkID,
			Title:     leg.Title,
			Files:     append([]string(nil), leg.Files...),
			DependsOn: append([]string(nil), leg.DependsOn...),
			Verify:    append([]string(nil), leg.Verify...),
			Default:   leg.Default,
		})
	}
	bp.Tasks = out
}

func stripTasksBlockRange(content string, blockStart, blockEnd int) string {
	if blockStart < 0 || blockEnd < blockStart || blockEnd > len(content) {
		return content
	}
	return content[:blockStart] + content[blockEnd:]
}

func completionCriteria(task rawTask) []string {
	out := []string{"job:complete", "summary:present"}
	for _, f := range task.Files {
		f = strings.TrimSpace(f)
		if f != "" {
			out = append(out, "file:modified:"+f)
		}
	}
	for _, cmd := range task.Verify {
		cmd = strings.TrimSpace(cmd)
		if cmd != "" {
			out = append(out, "test:pass:"+cmd)
		}
	}
	return out
}

func formatGraphError(e *GraphError) string {
	switch e.Reason {
	case "tasks_block_unclosed":
		return "The blueprint tasks block is missing its closing --> marker."
	case "tasks_block_in_fence":
		return "The blueprint tasks block cannot appear inside a fenced code block."
	case "tasks_block_multiple":
		return "The blueprint contains multiple tasks blocks; only one is allowed."
	case "tasks_json_invalid":
		return "The blueprint tasks block is not valid JSON."
	case "tasks_unknown_field":
		if e.Field != "" {
			return fmt.Sprintf("The blueprint tasks block contains an unknown field %q.", e.Field)
		}
		return "The blueprint tasks block contains an unknown field."
	case "task_id_invalid":
		return fmt.Sprintf("Task ID %q is empty, has leading/trailing whitespace, or exceeds %d characters.", e.Task, maxWorkIDLen)
	case "task_id_duplicate":
		return fmt.Sprintf("Duplicate task ID %q.", e.Task)
	case "dependency_invalid":
		return fmt.Sprintf("Task %q has an invalid dependency %q.", e.Task, e.Other)
	case "dependency_self":
		return fmt.Sprintf("Task %q cannot depend on itself.", e.Task)
	case "dependency_repeated":
		return fmt.Sprintf("Task %q lists dependency %q more than once.", e.Task, e.Other)
	case "dependency_unknown":
		return fmt.Sprintf("Task %q depends on unknown task %q.", e.Task, e.Other)
	case "dependency_cycle":
		return fmt.Sprintf("Task dependency cycle involving %q.", e.Task)
	case "write_paths_overlap":
		return fmt.Sprintf("Unordered tasks %q and %q have overlapping write paths.", e.Task, e.Other)
	default:
		return e.Error()
	}
}

func cleanVerify(in []string) []string {
	var out []string
	for _, raw := range in {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func isKnownTaskField(key string) bool {
	return strings.EqualFold(key, "id") ||
		strings.EqualFold(key, "title") ||
		strings.EqualFold(key, "files") ||
		strings.EqualFold(key, "depends_on") ||
		strings.EqualFold(key, "verify")
}

func firstUnknownTaskField(raw string) (string, error) {
	var objs []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &objs); err != nil {
		return "", err
	}
	for _, obj := range objs {
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if !isKnownTaskField(k) {
				return k, nil
			}
		}
	}
	return "", nil
}

func extractStrictTasks(content string, opts ParseOptions) ([]rawTask, int, int, bool, error) {
	start, inFence, multiple := locateTasksMarker(content)
	if inFence {
		return nil, -1, -1, true, &GraphError{Reason: "tasks_block_in_fence"}
	}
	if start < 0 {
		return nil, -1, -1, false, nil
	}
	rest := content[start+len(tasksMarkerStart):]
	end := strings.Index(rest, tasksMarkerEnd)
	if end < 0 {
		return nil, -1, -1, true, &GraphError{Reason: "tasks_block_unclosed"}
	}
	blockEnd := start + len(tasksMarkerStart) + end + len(tasksMarkerEnd)
	if multiple || strings.Contains(content[blockEnd:], tasksMarkerStart) {
		return nil, start, blockEnd, true, &GraphError{Reason: "tasks_block_multiple"}
	}
	raw := strings.TrimSpace(rest[:end])
	if raw == "" {
		return nil, start, blockEnd, true, nil
	}
	var tasks []rawTask
	dec := json.NewDecoder(strings.NewReader(raw))
	if err := dec.Decode(&tasks); err != nil {
		return nil, start, blockEnd, true, &GraphError{Reason: "tasks_json_invalid"}
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, start, blockEnd, true, &GraphError{Reason: "tasks_json_invalid"}
	}
	if !opts.AllowUnknownFields {
		field, err := firstUnknownTaskField(raw)
		if err != nil {
			return nil, start, blockEnd, true, &GraphError{Reason: "tasks_json_invalid"}
		}
		if field != "" {
			return nil, start, blockEnd, true, &GraphError{Reason: "tasks_unknown_field", Field: field}
		}
	}
	return tasks, start, blockEnd, true, nil
}

// locateTasksMarker scans content line by line to detect a tasks marker inside
// a markdown code fence or multiple tasks markers in the document.
func locateTasksMarker(content string) (start int, inFence bool, multiple bool) {
	start = -1
	var fenceChar byte
	fenceLen := 0
	offset := 0
	for offset < len(content) {
		nl := strings.IndexByte(content[offset:], '\n')
		var line string
		nextOffset := len(content)
		if nl >= 0 {
			line = content[offset : offset+nl]
			nextOffset = offset + nl + 1
		} else {
			line = content[offset:]
		}
		trimmed := strings.TrimLeft(line, " \t")
		if fenceLen == 0 {
			if len(trimmed) >= 3 && (trimmed[0] == '`' || trimmed[0] == '~') {
				ch := trimmed[0]
				n := 0
				for n < len(trimmed) && trimmed[n] == ch {
					n++
				}
				if n >= 3 && (ch != '`' || !strings.ContainsRune(trimmed[n:], '`')) {
					fenceChar, fenceLen = ch, n
					offset = nextOffset
					continue
				}
			}
			if idx := strings.Index(line, tasksMarkerStart); idx >= 0 {
				if start < 0 {
					start = offset + idx
				} else {
					multiple = true
				}
			}
		} else {
			if len(trimmed) >= fenceLen && trimmed[0] == fenceChar {
				n := 0
				for n < len(trimmed) && trimmed[n] == fenceChar {
					n++
				}
				if n >= fenceLen && strings.TrimSpace(trimmed[n:]) == "" {
					fenceChar, fenceLen = 0, 0
					offset = nextOffset
					continue
				}
			}
			if strings.Contains(line, tasksMarkerStart) {
				return -1, true, false
			}
		}
		offset = nextOffset
	}
	return start, false, multiple
}

func validateLegGraph(legs []LegSpec) error {
	byID := make(map[string]LegSpec, len(legs))
	for _, leg := range legs {
		if _, exists := byID[leg.WorkID]; exists {
			return &GraphError{Reason: "task_id_duplicate", Task: leg.WorkID}
		}
		byID[leg.WorkID] = leg
	}
	for _, leg := range legs {
		seen := make(map[string]bool, len(leg.DependsOn))
		for _, raw := range leg.DependsOn {
			dep := strings.TrimSpace(raw)
			switch {
			case dep == "" || dep != raw:
				return &GraphError{Reason: "dependency_invalid", Task: leg.WorkID, Other: raw}
			case dep == leg.WorkID:
				return &GraphError{Reason: "dependency_self", Task: leg.WorkID}
			case seen[dep]:
				return &GraphError{Reason: "dependency_repeated", Task: leg.WorkID, Other: dep}
			case byID[dep].WorkID == "":
				return &GraphError{Reason: "dependency_unknown", Task: leg.WorkID, Other: dep}
			}
			seen[dep] = true
		}
	}
	ancestors, err := computeAncestors(legs, byID)
	if err != nil {
		return err
	}
	for i := 0; i < len(legs); i++ {
		for j := i + 1; j < len(legs); j++ {
			a, b := legs[i], legs[j]
			if ancestors[a.WorkID][b.WorkID] || ancestors[b.WorkID][a.WorkID] {
				continue
			}
			if a.ScopeMode == defaultScopeMode && b.ScopeMode == defaultScopeMode && PathsOverlap(a.Files, b.Files) {
				return &GraphError{Reason: "write_paths_overlap", Task: a.WorkID, Other: b.WorkID}
			}
		}
	}
	return nil
}

func computeAncestors(legs []LegSpec, byID map[string]LegSpec) (map[string]map[string]bool, error) {
	visiting := make(map[string]bool, len(legs))
	memo := make(map[string]map[string]bool, len(legs))
	var visit func(string) (map[string]bool, error)
	visit = func(id string) (map[string]bool, error) {
		if visiting[id] {
			return nil, &GraphError{Reason: "dependency_cycle", Task: id}
		}
		if got, ok := memo[id]; ok {
			return got, nil
		}
		visiting[id] = true
		set := make(map[string]bool)
		for _, dep := range byID[id].DependsOn {
			set[dep] = true
			trans, err := visit(dep)
			if err != nil {
				return nil, err
			}
			for up := range trans {
				set[up] = true
			}
		}
		visiting[id] = false
		memo[id] = set
		return set, nil
	}
	for _, leg := range legs {
		if _, err := visit(leg.WorkID); err != nil {
			return nil, err
		}
	}
	return memo, nil
}

// PathsOverlap reports whether two write-path scopes can touch the same file.
func PathsOverlap(a, b []string) bool {
	ca := CleanPaths(a)
	cb := CleanPaths(b)
	if len(ca) == 0 || len(cb) == 0 {
		return true
	}
	for _, pa := range ca {
		for _, pb := range cb {
			if singlePathOverlap(pa, pb) {
				return true
			}
		}
	}
	return false
}

func singlePathOverlap(a, b string) bool {
	if isUniversalGlob(a) || isUniversalGlob(b) || a == b {
		return true
	}
	globA := hasGlobMeta(a)
	globB := hasGlobMeta(b)
	switch {
	case !globA && !globB:
		return pathglob.Covers(a, b) || pathglob.Covers(b, a)
	case globA && !globB:
		return globOverlapsLiteral(a, b)
	case !globA && globB:
		return globOverlapsLiteral(b, a)
	}
	segsA := strings.Split(a, "/")
	segsB := strings.Split(b, "/")
	minLen := min(len(segsA), len(segsB))
	for i := 0; i < minLen; i++ {
		if segsA[i] == "**" || segsB[i] == "**" {
			return true
		}
		if segmentsDisjoint(segsA[i], segsB[i]) {
			return false
		}
	}
	return len(segsA) == len(segsB)
}

func globOverlapsLiteral(pattern, literal string) bool {
	if pathglob.Covers(pattern, literal) {
		return true
	}
	normLit := pathglob.NormalizeRel(literal)
	if normLit == "" {
		return false
	}
	return globMatchesUnderDir(strings.Split(pattern, "/"), strings.Split(normLit, "/"))
}

func globMatchesUnderDir(patSegs, dirSegs []string) bool {
	if len(dirSegs) == 0 {
		return len(patSegs) > 0
	}
	if len(patSegs) == 0 {
		return false
	}
	if patSegs[0] == "**" {
		return true
	}
	if !pathglob.Match(patSegs[0], dirSegs[0]) {
		return false
	}
	return globMatchesUnderDir(patSegs[1:], dirSegs[1:])
}

func hasGlobMeta(s string) bool {
	return strings.ContainsAny(s, "*?[")
}

// segmentsDisjoint reports whether two single-segment path patterns can be
// proven to have an empty intersection. When in doubt, it returns false so
// callers conservatively treat the patterns as overlapping.
func segmentsDisjoint(a, b string) bool {
	globA := hasGlobMeta(a)
	globB := hasGlobMeta(b)
	switch {
	case !globA && !globB:
		return a != b
	case globA && !globB:
		return !pathglob.Match(a, b)
	case !globA && globB:
		return !pathglob.Match(b, a)
	default:
		preA := a[:strings.IndexAny(a, "*?[")]
		preB := b[:strings.IndexAny(b, "*?[")]
		if n := min(len(preA), len(preB)); preA[:n] != preB[:n] {
			return true
		}
		sufA := literalGlobSuffix(a)
		sufB := literalGlobSuffix(b)
		if n := min(len(sufA), len(sufB)); sufA[len(sufA)-n:] != sufB[len(sufB)-n:] {
			return true
		}
		return false
	}
}

func literalGlobSuffix(p string) string {
	idx := strings.LastIndexAny(p, "*?[]")
	if idx < 0 {
		return p
	}
	return p[idx+1:]
}

func isUniversalGlob(p string) bool {
	return p == "." || p == "*" || p == "**" || p == "**/*"
}

// CleanPaths normalizes and deduplicates task write-path entries.
func CleanPaths(in []string) []string {
	var out []string
	seen := make(map[string]bool, len(in))
	for _, raw := range in {
		trimmed := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
		trimmed = strings.TrimPrefix(trimmed, "./")
		if trimmed == "" {
			continue
		}
		cleaned := path.Clean(trimmed)
		if strings.Contains(trimmed, "**") {
			cleaned = trimmed
		}
		if !seen[cleaned] {
			seen[cleaned] = true
			out = append(out, cleaned)
		}
	}
	return out
}
