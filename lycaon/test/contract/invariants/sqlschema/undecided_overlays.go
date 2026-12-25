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

// undecidedOverlayPartAExemptions names the root-removal sites handled by #4287
// (ruling 1136 part a) until that PR lands alongside this branch.
var undecidedOverlayPartAExemptions = map[string]bool{
	"lycaon/internal/project/root_blockers.sql":                true,
	"lycaon/internal/db/queries/projects.sql":                  true,
	"lycaon/internal/session/projectcontrol/root_dependents.go": true,
	"lycaon/internal/harnessfixture/overlays.go":               true,
}

func undecidedChangesIgnoreRoundOutcome(r *invariants.Run) {
	checkSQLUndecidedOverlay(r, invariants.SchemaPath, r.Text(invariants.SchemaPath))
	for _, f := range r.Tree("lycaon", ".sql") {
		root, _, _ := strings.Cut(f.Rel, "/")
		if !slices.Contains(invariants.Source, root) {
			continue
		}
		rel := path.Join("lycaon", f.Rel)
		if rel == invariants.SchemaPath || strings.Contains(rel, "/migrations/") || undecidedOverlayPartAExemptions[rel] {
			continue
		}
		checkSQLUndecidedOverlay(r, rel, f.Text())
	}
	files := r.GoFiles(func(f *invariants.GoFile) bool {
		return !f.IsTest && !strings.HasSuffix(f.Rel, ".sql.go") && !strings.Contains(f.Rel, "/migrations/")
	}, invariants.Source...)
	for _, f := range files {
		if undecidedOverlayPartAExemptions[f.Rel] {
			continue
		}
		invariants.StringLits(f.Syntax(), func(lit *ast.BasicLit, text string) {
			if finding := findSQLCompletePendingJoin(text); finding != "" {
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

func findSQLCompletePendingJoin(sql string) string {
	if findSQLCompletePendingJoinOffset(sql) >= 0 {
		return "joins status = 'complete' with pending merge_status"
	}
	return ""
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
		branchPos := stmtOffset
		for _, branch := range sqlUnionSplitRe.Split(stmt, -1) {
			whereIdx := sqlWhereSplitRe.FindStringIndex(branch)
			if whereIdx != nil {
				clause := branch[whereIdx[1]:]
				for _, conj := range sqlOrSplitRe.Split(clause, -1) {
					if m := sqlCompleteStatusRe.FindStringIndex(conj); m != nil && sqlPendingMergeRe.MatchString(conj) {
						return branchPos + whereIdx[1] + m[0]
					}
				}
			}
			branchPos += len(branch)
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
