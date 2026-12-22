package forbiddencalls

import (
	"go/ast"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var typedProofNotFSShape = []invariants.Invariant{{
	// Completion, artifact, and gate checks never treat directory contents or
	// emptiness (os.ReadDir, filepath.Walk, filepath.WalkDir, io/fs.WalkDir) as
	// proof of work (GB10 I8, first case GB06-F2 / #2911).
	Name: "completion-and-gates-never-read-dir-as-proof",
	Claim:   "Completion and gate code use typed evidence because directory contents cannot prove work.",
	Anchors: []invariants.Anchor{
		invariants.Package("internal/session/workercompletion"),
		invariants.Package("internal/session/closeoutassembly"),
		invariants.Package("internal/workflow/gates"),
	},
	Check: func(r *invariants.Run) {
		targets := []invariants.Identity{
			{Pkg: "os", Name: "ReadDir"},
			{Pkg: "path/filepath", Name: "Walk"},
			{Pkg: "path/filepath", Name: "WalkDir"},
			{Pkg: "io/fs", Name: "WalkDir"},
		}
		files := r.GoFiles(invariants.Production,
			"internal/session/workercompletion",
			"internal/session/closeoutassembly",
			"internal/workflow/gates",
		)
		for _, f := range files {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, f.Rel, "%s inspects filesystem directory shape; completion and gate proof must come from typed facts (GB10 I8)", ref.Object)
			}, targets...)
			// Match Readdir and Readdirnames by name because interfaces and other
			// file-like types share these method names beyond *os.File.
			invariants.CallExprs(f.Syntax(), func(call *ast.CallExpr) {
				name := invariants.CalleeName(call)
				if name != "Readdir" && name != "Readdirnames" {
					return
				}
				r.ReportAt(call.Pos(), f.Rel, "%s inspects filesystem directory shape; completion and gate proof must come from typed facts (GB10 I8)", name)
			})
		}
	},
}}
