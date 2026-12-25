package sqlschema

import (
	"go/ast"
	"go/token"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var (
	sqlCompleteStatusRe = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])(?:[a-z_][a-z0-9_]*\.)?status\s*(?:=\s*'complete'|in\s*\(\s*'complete'\s*\))`)
	sqlPendingMergeRe   = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])(?:[a-z_][a-z0-9_]*\.)?merge_status\s*(?:=\s*'pending'|in\s*\([^)]*'pending'[^)]*\))`)
	sqlUnionSplitRe     = regexp.MustCompile(`(?i)\bunion(?:\s+all)?\b`)
	sqlOrSplitRe        = regexp.MustCompile(`(?i)\bor\b`)
	sqlWhereSplitRe     = regexp.MustCompile(`(?i)\bwhere\b`)
	sqlBlockCommentRe   = regexp.MustCompile(`(?s)/\*.*?\*/`)
)

func undecidedChangesIgnoreRoundOutcome(r *invariants.Run) {
	checkSQLUndecidedOverlay(r, invariants.SchemaPath, r.Text(invariants.SchemaPath))
	for _, f := range r.Tree("lycaon", ".sql") {
		root, _, _ := strings.Cut(f.Rel, "/")
		if !slices.Contains(invariants.Source, root) {
			continue
		}
		rel := path.Join("lycaon", f.Rel)
		if rel == invariants.SchemaPath || strings.Contains(rel, "/migrations/") {
			continue
		}
		checkSQLUndecidedOverlay(r, rel, f.Text())
	}
	files := r.GoFiles(func(f *invariants.GoFile) bool {
		return !f.IsTest && !strings.HasSuffix(f.Rel, ".sql.go") && !strings.Contains(f.Rel, "/migrations/")
	}, invariants.Source...)
	for _, f := range files {
		invariants.StringLits(f.Syntax(), func(lit *ast.BasicLit, text string) {
			if findSQLCompletePendingJoinOffset(text) >= 0 {
				r.ReportAt(lit.Pos(), f.Site(lit.Pos()), "SQL joins complete worker status with pending merge_status; query undecided_worker_overlays instead")
			}
		})
		checkGoUndecidedOverlay(r, f)
	}
}

func checkSQLUndecidedOverlay(r *invariants.Run, rel, text string) {
	if offset := findSQLCompletePendingJoinOffset(text); offset >= 0 {
		r.ReportInput(invariants.TextSite(rel, text, offset, rel+":complete-and-pending"),
			"SQL joins status = 'complete' with pending merge_status; query undecided_worker_overlays instead")
	}
}

func splitSpans(text string, sep *regexp.Regexp) [][2]int {
	matches := sep.FindAllStringIndex(text, -1)
	spans := make([][2]int, 0, len(matches)+1)
	start := 0
	for _, m := range matches {
		spans = append(spans, [2]int{start, m[0]})
		start = m[1]
	}
	spans = append(spans, [2]int{start, len(text)})
	return spans
}

func findSQLCompletePendingJoinOffset(sql string) int {
	cleaned := blankMatches(sqlBlockCommentRe, blankSQLLineComments(sql))
	pos := 0
	for _, stmt := range strings.Split(cleaned, ";") {
		stmtOffset := pos
		pos += len(stmt) + 1
		if !sqlCompleteStatusRe.MatchString(stmt) || !sqlPendingMergeRe.MatchString(stmt) {
			continue
		}
		for _, branchSpan := range splitSpans(stmt, sqlUnionSplitRe) {
			branch := stmt[branchSpan[0]:branchSpan[1]]
			whereIdx := sqlWhereSplitRe.FindStringIndex(branch)
			if whereIdx == nil {
				continue
			}
			clauseStart := stmtOffset + branchSpan[0] + whereIdx[1]
			clause := branch[whereIdx[1]:]
			for _, conjSpan := range splitSpans(clause, sqlOrSplitRe) {
				conj := clause[conjSpan[0]:conjSpan[1]]
				if m := sqlCompleteStatusRe.FindStringIndex(conj); m != nil && sqlPendingMergeRe.MatchString(conj) {
					return clauseStart + conjSpan[0] + m[0]
				}
			}
		}
	}
	return -1
}

var (
	workerStatusCompleteID     = invariants.Identity{Pkg: "github.com/lycaon/lycaon/pkg/api", Name: "WorkerStatusComplete"}
	workerMergeStatusPendingID = invariants.Identity{Pkg: "github.com/lycaon/lycaon/pkg/api", Name: "WorkerMergeStatusPending"}
	workerMergeInFlightID      = invariants.Identity{Pkg: "github.com/lycaon/lycaon/pkg/api", Recv: "WorkerMergeStatus", Name: "IsInFlight"}
)

func checkGoUndecidedOverlay(r *invariants.Run, f *invariants.GoFile) {
	const msg = "joins WorkerStatusComplete with pending/in-flight overlay merge status; use WorkerTask.HasUndecidedOverlay or WorkerTaskOverlayOpen"
	hasComplete := func(node ast.Node) bool {
		found := false
		r.RefsTo(f, node, func(invariants.Reference) { found = true }, workerStatusCompleteID)
		return found
	}
	hasPendingOrInFlight := func(node ast.Node) bool {
		found := false
		r.RefsTo(f, node, func(invariants.Reference) { found = true }, workerMergeStatusPendingID)
		if !found {
			r.CallsTo(f, node, invariants.AcceptUse("method value"), func(*ast.CallExpr, invariants.Identity) { found = true }, workerMergeInFlightID)
		}
		return found
	}
	ast.Inspect(f.Syntax(), func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BinaryExpr:
			if (node.Op == token.LAND || node.Op == token.LOR) && hasComplete(node) && hasPendingOrInFlight(node) {
				r.ReportAt(node.Pos(), f.Site(node.Pos()), msg)
				return false
			}
		case *ast.CaseClause:
			for _, expr := range node.List {
				if hasPendingOrInFlight(expr) {
					for _, stmt := range node.Body {
						if ifStmt, ok := stmt.(*ast.IfStmt); ok && hasComplete(ifStmt.Cond) {
							r.ReportAt(ifStmt.Pos(), f.Site(ifStmt.Pos()), msg)
						}
					}
				}
			}
		}
		return true
	})
}
