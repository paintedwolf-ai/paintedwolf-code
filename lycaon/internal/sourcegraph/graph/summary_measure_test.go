package graph

import (
	"testing"
	"unsafe"
)

func TestSummaryStructSizeBounds(t *testing.T) {
	checks := []struct {
		name  string
		got   uintptr
		bound uintptr
	}{
		{"fileSummary", unsafe.Sizeof(fileSummary{}), summaryBaseSize},
		{"string", unsafe.Sizeof(""), summaryStringHeader},
		{"packageExport", unsafe.Sizeof(packageExport{}), summaryPkgSize},
		{"goFuncExport", unsafe.Sizeof(goFuncExport{}), summaryGoFuncSize},
		{"summaryDecl", unsafe.Sizeof(summaryDecl{}), summaryDeclSize},
		{"reexportEntry", unsafe.Sizeof(reexportEntry{}), summaryReexportSize},
		{"invocation", unsafe.Sizeof(invocation{}), summaryCallSize},
	}
	for _, c := range checks {
		if c.got > c.bound {
			t.Errorf("%s actual size %d exceeds measurement bound %d", c.name, c.got, c.bound)
		}
	}
}
