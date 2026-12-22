package forbiddencalls

import (
	"github.com/lycaon/lycaon/test/contract/invariants"
)

var typedProofNotFSShape = []invariants.Invariant{{
	// Completion, artifact, and gate checks never treat directory contents or
	// emptiness (os.ReadDir, filepath.Walk, filepath.WalkDir, io/fs.WalkDir) as
	// proof of work (GB10 I8, first case GB06-F2 / #2911).
	Name: "completion-and-gates-never-read-dir-as-proof",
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
			{Pkg: "os", Recv: "File", Name: "Readdir"},
			{Pkg: "os", Recv: "File", Name: "Readdirnames"},
		}
		files := r.GoFiles(invariants.Production,
			"internal/session/workercompletion",
			"internal/session/closeoutassembly",
			"internal/workflow/gates",
		)
		for _, f := range files {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				if r.Exempt(f.Rel) {
					return
				}
				r.ReportAt(ref.Pos, "%s inspects filesystem directory shape; completion and gate proof must come from typed facts (GB10 I8)", ref.Object)
			}, targets...)
		}
	},
}}
