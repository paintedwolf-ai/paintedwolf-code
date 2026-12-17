package enumclosure

import (
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const verificationDir = "internal/session/verification"

// Every member of each closed pkg/api vocabulary the verification package
// reads is handled there, so a new member reaches the summary instead of
// being refused as unknown.
var verificationVocabularyRule = invariants.Invariant{
	Name:    "verification-summary-handles-every-vocabulary-member",
	Anchors: []invariants.Anchor{invariants.Package(verificationDir), invariants.Package("pkg/api")},
	Check: func(r *invariants.Run) {
		closed := closedVocabularies(r.TypedPackage("pkg/api").Types)
		members := consts(r, "pkg/api", func(c *types.Const) bool {
			return closed[vocabularyOf(c.Type())]
		})
		read := map[*types.TypeName]bool{}
		for _, pkg := range r.TypedPackages(verificationDir) {
			for _, obj := range pkg.Info.Uses {
				switch obj := obj.(type) {
				case *types.TypeName:
					if closed[obj] {
						read[obj] = true
					}
				case *types.Const:
					if members[obj.Name()] == obj {
						read[vocabularyOf(obj.Type())] = true
					}
				}
			}
		}
		r.Expect(len(read), "closed pkg/api vocabularies read in "+verificationDir)
		used := referenced(r, members, verificationDir)
		for _, name := range sortedKeys(members) {
			if read[vocabularyOf(members[name].Type())] && !used[name] {
				r.Report("api.%s is never handled in %s; add it to the summary's vocabulary switches", name, verificationDir)
			}
		}
	},
}

// closedVocabularies are the named string types whose package declares their
// full member list as a func() []T.
func closedVocabularies(pkg *types.Package) map[*types.TypeName]bool {
	out := map[*types.TypeName]bool{}
	scope := pkg.Scope()
	for _, name := range scope.Names() {
		fn, ok := scope.Lookup(name).(*types.Func)
		if !ok {
			continue
		}
		sig := fn.Type().(*types.Signature)
		if sig.Params().Len() != 0 || sig.Results().Len() != 1 {
			continue
		}
		slice, ok := sig.Results().At(0).Type().(*types.Slice)
		if !ok {
			continue
		}
		if member := vocabularyOf(slice.Elem()); member != nil && member.Pkg() == pkg {
			out[member] = true
		}
	}
	return out
}

// vocabularyOf returns the named string type t, or nil.
func vocabularyOf(t types.Type) *types.TypeName {
	named, ok := t.(*types.Named)
	if !ok {
		return nil
	}
	if basic, ok := named.Underlying().(*types.Basic); !ok || basic.Kind() != types.String {
		return nil
	}
	return named.Obj()
}
