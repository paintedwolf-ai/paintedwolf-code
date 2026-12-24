package failclosed

import (
	"cmp"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// The error of a store, or of a look at the disk, says that a question has no
// answer yet. It is passed on, or answered by an error of its own; the caller
// never gets an empty answer, false or nothing in its place. Which calls can
// fail this way follows from the calls themselves, through every function that
// returns such an error.
func storeErrorsAreNotAnswers(r *invariants.Run) {
	typed := r.Types()
	p := buildStoreProgram(typed)
	p.markBearing()
	found := map[token.Pos]silence{}
	names := map[token.Pos]string{}
	stores, bearing := 0, 0
	for _, site := range p.sites {
		if len(site.origins) == 0 {
			continue
		}
		bearing++
		pos := site.instr.Pos()
		if site.instr.Parent().Synthetic != "" || !pos.IsValid() {
			continue
		}
		stores++
		if lost := p.silenceOf(site); lost != "" {
			found[pos] = lost
			kind := "read"
			if site.instr.Common().Signature().Results().Len() == 1 {
				kind = "write"
			}
			names[pos] = kind + " " + site.instr.Parent().RelString(nil) + " <- " + calleeName(site.instr.Common()) +
				" {" + strings.Join(slices.Sorted(maps.Keys(site.origins)), ",") + "}"
		}
	}
	r.Expect(stores, "calls that can fail with the error of a store")
	positions := make([]token.Pos, 0, len(found))
	for pos := range found {
		positions = append(positions, pos)
	}
	slices.SortFunc(positions, func(a, b token.Pos) int {
		left, right := typed.Fset.Position(a), typed.Fset.Position(b)
		return cmp.Or(strings.Compare(left.Filename, right.Filename), cmp.Compare(left.Line, right.Line), cmp.Compare(left.Column, right.Column))
	})
	for _, pos := range positions {
		r.ReportAt(pos, "[%s] %s", found[pos], names[pos])
	}
	r.Report("measured %d functions, %d calls with an error, %d can bear a store error", len(p.funcs), len(p.sites), bearing)
}

func calleeName(common *ssa.CallCommon) string {
	if common.IsInvoke() {
		return types.TypeString(common.Value.Type(), nil) + "." + common.Method.Name()
	}
	if callee := common.StaticCallee(); callee != nil {
		return callee.RelString(nil)
	}
	return common.Value.Name()
}
