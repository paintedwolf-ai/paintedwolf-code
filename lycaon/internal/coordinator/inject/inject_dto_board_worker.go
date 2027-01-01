package inject

import (
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/packboard"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/pkg/api"
)

// BoardOrientationInjectSentinel is embedded in inject/board-orientation.md for dedup policy.
const BoardOrientationInjectSentinel = "<!-- lycaon-board-orientation:v1 -->"

// WorkerLegInjectSentinel is embedded in inject/worker-leg.md for dedup policy.
const WorkerLegInjectSentinel = "<!-- lycaon-worker-leg:v1 -->"

// ChecklistItemView is one numbered playbook row for worker-leg inject.
type ChecklistItemView struct {
	Index int
	Text  string
}

// BoardLineView is one orientation line for pongo render.
type BoardLineView struct {
	Text string
}

// SiblingNoteView is one finding of another worker for worker-leg inject.
type SiblingNoteView struct {
	ID      int64
	HasBody bool
	Agent   string
	Summary string
	Ref     string
}

// ReservedPathView is one sibling path reservation for worker-leg inject.
type ReservedPathView struct {
	Path     string
	Worker   string
	LegLabel string
}

// WorkerLegInjectData is the pongo data model for inject/worker-leg.md.
type WorkerLegInjectData struct {
	LegID               string
	AgentType           string
	WorkflowID          string
	Phase               string
	Topology            string
	WorkspaceKind       string
	RequiresIsolation   bool
	FailedLeaves        []string
	CompletionCriteria  []string
	Checklist           []ChecklistItemView
	ScanDigest          []string
	HasPeerFindings     bool
	SiblingNotesMore    bool
	SiblingNotesAfter   int64
	OtherWorkers        OtherWorkers
	SiblingNotes        []SiblingNoteView
	ReservedPaths       []ReservedPathView
	ReservedPathsUnread bool
	LayoutTopLevel      []string
	ReviewHandle        string
	ReviewWorker        string
	ViewKind            string
}

// BoardOrientationRootView is one root section for board-orientation inject.
type BoardOrientationRootView struct {
	Label     string
	Variable  string
	Lines     []BoardLineView
	Truncated bool
}

// BoardInjectData is the pongo data model for inject/board-orientation.md.
type BoardInjectData struct {
	Reader            prompts.Reader
	PackSentinel      string
	NowLine           string
	OmitDelegation    bool
	IncludeScanLegend bool
	RootCount         int
	MultiRoot         bool
	OrientationRoots  []BoardOrientationRootView
	RootOmittedCount  int
	WorkersOmitted    int
	Lines             []BoardLineView
	ScanCoverageQuery string
	// ReservedPathsUnread says that the held paths could not be read.
	ReservedPathsUnread bool
}

const (
	boardMultiRootDataBudget = api.MaxBoardInjectChars / 5
	boardRootViewLimit       = 2
)

// BuildBoardInjectData maps snapshot facts into inject DTO fields.
func BuildBoardInjectData(reader prompts.Reader, snap api.BoardSnapshot, scope packboard.InjectScope, omitDelegation, includeScanLegend bool, now time.Time) BoardInjectData {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	multiRoot := len(snap.OrientationRoots) >= 2
	lineBudget := api.MaxBoardInjectChars
	if multiRoot && scope == packboard.InjectScopeFull {
		lineBudget = boardMultiRootDataBudget
	}
	orientLines, _ := packboard.FormatInjectBodyScoped(snap, scope, omitDelegation, now, lineBudget)
	var scanCoverageQuery string
	if snap.Scans != nil && snap.Scans.CurrentAssessment != nil && packboard.ScanLimitationCount(snap.Scans.CurrentAssessment.WarningSummary) > 0 {
		scanCoverageQuery = packboard.ScanCoverageQuery(scannedRootOperand(reader), snap.Scans.CurrentAssessment.AssessmentID)
	}
	nowLine := packboard.FormatNowLine(now)
	lines := make([]BoardLineView, 0, len(orientLines))
	for i, text := range orientLines {
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		if i == 0 && strings.HasPrefix(text, "Now: ") {
			nowLine = text
			continue
		}
		lines = append(lines, BoardLineView{Text: text})
	}
	rootCount := 1
	if reader.Valid() {
		rootCount = reader.RootCount()
	}
	if multiRoot {
		rootCount = len(snap.OrientationRoots)
	}
	var orientationRoots []BoardOrientationRootView
	rootOmittedCount := 0
	if multiRoot && scope == packboard.InjectScopeFull {
		orientationRoots, rootOmittedCount = boardRootViews(snap.OrientationRoots)
	}
	workersOmitted := 0
	if named := packboard.NamedWorkersFromSnapshot(snap); len(named) > packboard.MaxOrientationWorkers {
		workersOmitted = len(named) - packboard.MaxOrientationWorkers
	}
	return BoardInjectData{
		Reader:              reader,
		PackSentinel:        packboard.InjectSentinel(scope),
		NowLine:             nowLine,
		OmitDelegation:      omitDelegation,
		IncludeScanLegend:   includeScanLegend,
		RootCount:           rootCount,
		MultiRoot:           multiRoot,
		OrientationRoots:    orientationRoots,
		RootOmittedCount:    rootOmittedCount,
		WorkersOmitted:      workersOmitted,
		Lines:               lines,
		ScanCoverageQuery:   scanCoverageQuery,
		ReservedPathsUnread: packboard.ReservationsUnread(snap),
	}
}

// scannedRootOperand is the reader's database operand for the active root,
// which is the root a board reports scans of. It is empty when the reader may
// not read that root's scan records.
func scannedRootOperand(reader prompts.Reader) string {
	if !reader.CanQueryTable(string(recordrelations.ScanCoverage)) {
		return ""
	}
	facts, err := prompts.Vars(reader, nil)
	if err != nil {
		return ""
	}
	roots, _ := facts["workspace_roots"].([]map[string]any)
	for _, row := range roots {
		if row["is_active"] == true {
			claim, _ := row["database"].(prompts.DatabaseClaim)
			return claim.Operand
		}
	}
	return ""
}

func boardRootViews(roots []api.BoardOrientationRoot) ([]BoardOrientationRootView, int) {
	limit := min(len(roots), boardRootViewLimit)
	views := make([]BoardOrientationRootView, 0, limit)
	remaining := boardMultiRootDataBudget
	for i := range limit {
		label := strings.TrimSpace(roots[i].Label)
		if label == "" {
			label = "folder"
		}
		variable := strings.TrimSpace(roots[i].Variable)
		cost := len(label) + len(variable) + 12
		if cost > remaining {
			break
		}
		views = append(views, BoardOrientationRootView{Label: label, Variable: variable, Truncated: roots[i].Truncated})
		remaining -= cost
	}
	for i := range views {
		lines := packboard.RepoOrientationLines(roots[i].Brief)
		view := &views[i]
		for _, text := range lines {
			text = strings.TrimSpace(text)
			if text == "" {
				continue
			}
			if len(text)+1 > remaining {
				view.Truncated = true
				break
			}
			view.Lines = append(view.Lines, BoardLineView{Text: text})
			remaining -= len(text) + 1
		}
	}
	return views, len(roots) - len(views)
}

// BoardInjectToMap converts the DTO for pongo2 render against its validated Reader.
func BoardInjectToMap(data BoardInjectData) (map[string]any, error) {
	if !data.Reader.Valid() {
		return nil, fmt.Errorf("board inject requires a valid reader")
	}
	lines := make([]map[string]any, len(data.Lines))
	for i, line := range data.Lines {
		lines[i] = map[string]any{"text": line.Text}
	}
	shown := []string{data.NowLine}
	for _, line := range data.Lines {
		shown = append(shown, line.Text)
	}
	for _, root := range data.OrientationRoots {
		for _, line := range root.Lines {
			shown = append(shown, line.Text)
		}
	}
	orientationRoots := make([]map[string]any, len(data.OrientationRoots))
	for i, root := range data.OrientationRoots {
		rootLines := make([]map[string]any, len(root.Lines))
		for j, line := range root.Lines {
			rootLines[j] = map[string]any{"text": line.Text}
		}
		orientationRoots[i] = map[string]any{
			"label":     root.Label,
			"variable":  root.Variable,
			"lines":     rootLines,
			"truncated": root.Truncated,
		}
	}
	occurrence := map[string]any{
		"pack_sentinel":         data.PackSentinel,
		"now_line":              data.NowLine,
		"omit_delegation":       data.OmitDelegation,
		"include_scan_legend":   data.IncludeScanLegend,
		"board_rows":            packboard.RowNames(shown),
		"orientation_roots":     orientationRoots,
		"root_omitted_count":    data.RootOmittedCount,
		"workers_omitted":       data.WorkersOmitted,
		"lines":                 lines,
		"scan_coverage_query":   data.ScanCoverageQuery,
		"reserved_paths_unread": data.ReservedPathsUnread,
	}
	return prompts.Vars(data.Reader, occurrence)
}

// BuildWorkerLegInjectData maps worker leg context into inject DTO fields.
func BuildWorkerLegInjectData(ctx WorkerLegContext) WorkerLegInjectData {
	ctx = BuildWorkerPromptContext(ctx)
	checklist := make([]ChecklistItemView, 0, len(ctx.Checklist))
	for i, item := range ctx.Checklist {
		text := strings.TrimSpace(item)
		if text == "" {
			continue
		}
		checklist = append(checklist, ChecklistItemView{Index: i + 1, Text: text})
	}
	siblingNotes := make([]SiblingNoteView, 0, len(ctx.SiblingNotes))
	for _, note := range ctx.SiblingNotes {
		summary := strings.TrimSpace(note.Summary)
		if summary == "" {
			continue
		}
		siblingNotes = append(siblingNotes, SiblingNoteView{
			ID: note.ID, HasBody: note.HasBody,
			Agent:   strings.TrimSpace(note.Agent),
			Summary: summary,
			Ref:     strings.TrimSpace(note.Ref),
		})
	}
	reservedPaths := make([]ReservedPathView, 0, len(ctx.ReservedPaths))
	for _, hold := range ctx.ReservedPaths {
		path := strings.TrimSpace(hold.Path)
		if path == "" {
			continue
		}
		reservedPaths = append(reservedPaths, ReservedPathView{
			Path:     path,
			Worker:   strings.TrimSpace(hold.Worker),
			LegLabel: strings.TrimSpace(hold.LegLabel),
		})
	}
	return WorkerLegInjectData{
		LegID:               strings.TrimSpace(ctx.LegID),
		AgentType:           strings.TrimSpace(ctx.AgentType),
		WorkflowID:          strings.TrimSpace(ctx.WorkflowID),
		Phase:               strings.TrimSpace(ctx.PhaseID),
		Topology:            strings.TrimSpace(ctx.TopologyPattern),
		WorkspaceKind:       strings.TrimSpace(string(ctx.WorkspaceKind)),
		RequiresIsolation:   ctx.RequiresIsolation,
		FailedLeaves:        append([]string(nil), ctx.FailedLeaves...),
		CompletionCriteria:  append([]string(nil), ctx.CompletionCriteria...),
		Checklist:           checklist,
		ScanDigest:          append([]string(nil), ctx.ScanDigest...),
		HasPeerFindings:     ctx.HasPeerFindings || len(ctx.SiblingNotes) > 0,
		SiblingNotes:        siblingNotes,
		SiblingNotesMore:    ctx.SiblingNotesMore,
		SiblingNotesAfter:   ctx.SiblingNotesAfter,
		ReservedPaths:       reservedPaths,
		ReservedPathsUnread: ctx.ReservedPathsUnread,
		OtherWorkers:        ctx.OtherWorkers,
		LayoutTopLevel:      append([]string(nil), ctx.LayoutTopLevel...),
		ReviewHandle:        strings.TrimSpace(ctx.ReviewHandle),
		ReviewWorker:        strings.TrimSpace(ctx.ReviewWorker),
		ViewKind:            strings.TrimSpace(ctx.ViewKind),
	}
}

// WorkerLegInjectToMap converts the DTO for pongo2 render.
func WorkerLegInjectToMap(data WorkerLegInjectData) map[string]any {
	var partial []CutList
	checklistRows, omitted := boundWorkerRows(data.Checklist)
	if omitted > 0 {
		partial = append(partial, CutList{List: CutListChecklist, Shown: len(checklistRows), Omitted: omitted})
	}
	checklist := make([]map[string]any, len(checklistRows))
	for i, item := range checklistRows {
		checklist[i] = map[string]any{
			"index": item.Index,
			"text":  item.Text,
		}
	}
	siblingRows, omitted := boundWorkerRows(data.SiblingNotes)
	if omitted > 0 {
		partial = append(partial, CutList{List: CutListSiblingNotes, Shown: len(siblingRows), Omitted: omitted})
	}
	siblingNotes := make([]map[string]any, len(siblingRows))
	for i, note := range siblingRows {
		siblingNotes[i] = map[string]any{
			"id": note.ID, "has_body": note.HasBody,
			"agent":   note.Agent,
			"summary": note.Summary,
			"ref":     note.Ref,
		}
	}
	reservedRows, omitted := boundWorkerRows(data.ReservedPaths)
	if omitted > 0 {
		partial = append(partial, CutList{List: CutListReservedPaths, Shown: len(reservedRows), Omitted: omitted})
	}
	reservedPaths := make([]map[string]any, len(reservedRows))
	for i, hold := range reservedRows {
		reservedPaths[i] = map[string]any{
			"path":      hold.Path,
			"worker":    hold.Worker,
			"leg_label": hold.LegLabel,
		}
	}
	failedLeaves, omitted := boundWorkerRows(data.FailedLeaves)
	if omitted > 0 {
		partial = append(partial, CutList{List: CutListFailedLeaves, Shown: len(failedLeaves), Omitted: omitted})
	}
	completionCriteria, omitted := boundWorkerRows(data.CompletionCriteria)
	if omitted > 0 {
		partial = append(partial, CutList{List: CutListCompletionCriteria, Shown: len(completionCriteria), Omitted: omitted})
	}
	scanDigest, omitted := boundWorkerRows(data.ScanDigest)
	if omitted > 0 {
		partial = append(partial, CutList{List: CutListScanDigest, Shown: len(scanDigest), Omitted: omitted})
	}
	layoutTopLevel, omitted := boundWorkerRows(data.LayoutTopLevel)
	if omitted > 0 {
		partial = append(partial, CutList{List: CutListLayoutTopLevel, Shown: len(layoutTopLevel), Omitted: omitted})
	}
	return map[string]any{
		"review_handle":         data.ReviewHandle,
		"review_worker":         data.ReviewWorker,
		"view_kind":             data.ViewKind,
		"leg_id":                data.LegID,
		"agent_type":            data.AgentType,
		"workflow_id":           data.WorkflowID,
		"phase":                 data.Phase,
		"topology":              data.Topology,
		"workspace_kind":        data.WorkspaceKind,
		"requires_isolation":    data.RequiresIsolation,
		"failed_leaves":         failedLeaves,
		"completion_criteria":   completionCriteria,
		"checklist":             checklist,
		"scan_digest":           scanDigest,
		"has_peer_findings":     data.HasPeerFindings,
		"sibling_notes_more":    data.SiblingNotesMore,
		"sibling_notes_after":   data.SiblingNotesAfter,
		"sibling_notes":         siblingNotes,
		"reserved_paths":        reservedPaths,
		"other_workers":         string(data.OtherWorkers),
		"reserved_paths_unread": data.ReservedPathsUnread,
		"layout_top_level":      layoutTopLevel,
		"partial_collections":   cutListRows(partial),
	}
}

func boundWorkerRows[T any](rows []T) ([]T, int) {
	if len(rows) <= pongoplain.MaxCollectionItems {
		return rows, 0
	}
	return rows[:pongoplain.MaxCollectionItems], len(rows) - pongoplain.MaxCollectionItems
}
