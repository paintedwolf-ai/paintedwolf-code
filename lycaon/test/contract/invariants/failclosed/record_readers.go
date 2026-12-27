package failclosed

import (
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const coordinationRecordsDir = "internal/coordinationrecords"

// recordReadersCanReportGaps enforces that every reader slot on
// recordrelations.Readers and every read* method on coordinationrecords.Deps
// returns ([]Row, []recordrelations.Incomplete, error) so no reader can drop a
// row without a gap channel.
func recordReadersCanReportGaps(r *invariants.Run) {
	relPkg := r.TypedPackage("internal/recordrelations")
	if obj := relPkg.Types.Scope().Lookup("CompleteReader"); obj != nil {
		r.ReportAt(obj.Pos(), "internal/recordrelations:CompleteReader", "%s", "recordrelations.CompleteReader must not exist; every reader must return ([]Row, []Incomplete, error)")
	}
	incObj, ok := relPkg.Types.Scope().Lookup("Incomplete").(*types.TypeName)
	if !ok {
		r.Fatalf("internal/recordrelations.Incomplete is not a type")
	}
	incSlice := types.NewSlice(incObj.Type())

	readersObj, ok := relPkg.Types.Scope().Lookup("Readers").(*types.TypeName)
	if !ok {
		r.Fatalf("internal/recordrelations.Readers is not a type")
	}
	readersStruct, ok := readersObj.Type().Underlying().(*types.Struct)
	if !ok {
		r.Fatalf("internal/recordrelations.Readers is not a struct")
	}
	checked := 0
	for i := 0; i < readersStruct.NumFields(); i++ {
		field := readersStruct.Field(i)
		sig, ok := field.Type().Underlying().(*types.Signature)
		if !ok {
			continue
		}
		checked++
		if !returnsIncompleteSlice(sig, incSlice) {
			r.ReportAt(field.Pos(), "internal/recordrelations.Readers."+field.Name(), "recordrelations.Readers.%s must return ([]Row, []Incomplete, error)", field.Name())
		}
	}

	coordPkg := r.TypedPackage(coordinationRecordsDir)
	depsObj, ok := coordPkg.Types.Scope().Lookup("Deps").(*types.TypeName)
	if !ok {
		r.Fatalf("%s.Deps is not a type", coordinationRecordsDir)
	}
	mset := types.NewMethodSet(depsObj.Type())
	for i := 0; i < mset.Len(); i++ {
		fn, ok := mset.At(i).Obj().(*types.Func)
		if !ok || !strings.HasPrefix(fn.Name(), "read") {
			continue
		}
		sig, ok := fn.Type().(*types.Signature)
		if !ok {
			continue
		}
		checked++
		if !returnsIncompleteSlice(sig, incSlice) {
			r.ReportAt(fn.Pos(), coordinationRecordsDir+":Deps."+fn.Name(), "%s.Deps.%s must return ([]Row, []recordrelations.Incomplete, error)", coordinationRecordsDir, fn.Name())
		}
	}
	r.Expect(checked, "record reader signatures checked")
}

func returnsIncompleteSlice(sig *types.Signature, incSlice types.Type) bool {
	res := sig.Results()
	if res == nil || res.Len() != 3 {
		return false
	}
	return types.Identical(res.At(1).Type(), incSlice)
}
