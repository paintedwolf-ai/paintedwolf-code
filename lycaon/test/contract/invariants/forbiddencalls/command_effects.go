package forbiddencalls

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var commandEffects = []invariants.Invariant{{
	Name:    "retired-slot-requires-journal-proof",
	Claim:   "Both history stores must establish retirement from the journal before clearing a recovery slot.",
	Anchors: []invariants.Anchor{invariants.Func("internal/projectsource", "recoverySlot"), invariants.Func("internal/projectsource", "retiredSlot.remove")},
	Exempt:  []invariants.Exemption{{Call: "check", Finding: "violation", Key: "internal/projectsource/source_history_retention.go:recoverySlot", Reason: "checks the committed receipt and history references"}},
	Check: func(r *invariants.Run) {
		pkg := r.TypedPackage("internal/projectsource")
		for _, f := range pkg.Files {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				var constructed ast.Expr
				switch expr := n.(type) {
				case *ast.CompositeLit:
					constructed = expr
				case *ast.CallExpr:
					id, _ := ast.Unparen(expr.Fun).(*ast.Ident)
					if pkg.Info.Types[expr.Fun].IsType() || pkg.Info.Uses[id] == types.Universe.Lookup("new") {
						constructed = expr
					}
				case *ast.ValueSpec:
					if expr.Type != nil && len(expr.Values) == 0 {
						if _, pointer := types.Unalias(pkg.Info.TypeOf(expr.Type)).(*types.Pointer); !pointer {
							constructed = expr.Type
						}
					}
				}
				if constructed != nil && namedToolType(pkg.Info.TypeOf(constructed), pkg.Types.Path(), "retiredSlot") {
					r.ReportAt(constructed.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: commandSite(f, constructed.Pos())}, "get a retired slot from recoverySlot")
				}
				return true
			})
		}
	},
}, {
	Name:    "project-source-removal-requires-reviewed-entry",
	Claim:   "Recovery slots may only be cleared through the retired receipt. Other removals must belong to a reviewed source operation.",
	Anchors: []invariants.Anchor{invariants.Func("internal/projectsource", "retiredSlot.remove")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/projectsource/source_history_retention.go:retiredSlot.remove", Reason: "compares the entry with the committed receipt"},
		{Call: "check", Finding: "violation", Key: "internal/projectsource/source_copy.go:clearSourceStage", Reason: "clears the verified staging tree"},
		{Call: "check", Finding: "violation", Key: "internal/projectsource/source_copy.go:SourceEffects.removeSourceStage", Reason: "clears the empty staging folder after publication"},
		{Call: "check", Finding: "violation", Key: "internal/projectsource/source_move.go:SourceEffects.publishSourceMove", Reason: "removes the held source after publication"},
		{Call: "check", Finding: "violation", Key: "internal/projectsource/source_trash.go:SourceEffects.disposeSourceEntry", Reason: "removes the reviewed source entry"},
	},
	Check: func(r *invariants.Run) {
		const effects = "github.com/lycaon/lycaon/internal/fseffect"
		for _, f := range r.GoFiles(invariants.Production, "internal/projectsource") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: commandSite(f, ref.Pos)}, "remove a recovery slot only through the retired receipt")
			},
				invariants.Identity{Pkg: "os", Name: "Remove"},
				invariants.Identity{Pkg: "os", Name: "RemoveAll"},
				invariants.Identity{Pkg: "os", Recv: "Root", Name: "Remove"},
				invariants.Identity{Pkg: "os", Recv: "Root", Name: "RemoveAll"},
				invariants.Identity{Pkg: effects, Name: "Remove"},
				invariants.Identity{Pkg: effects, Name: "RemoveTreeGuarded"},
				invariants.Identity{Pkg: effects, Recv: "TreeRemoval", Name: "Remove"},
			)
		}
	},
}}
