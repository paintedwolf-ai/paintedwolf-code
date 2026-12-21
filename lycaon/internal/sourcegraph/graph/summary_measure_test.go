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
		{"fileSummary", unsafe.Sizeof(fileSummary{}), 768},
		{"string", unsafe.Sizeof(""), 16},
		{"packageExport", unsafe.Sizeof(packageExport{}), 24},
		{"goFuncExport", unsafe.Sizeof(goFuncExport{}), 56},
		{"summaryDecl", unsafe.Sizeof(summaryDecl{}), 208},
		{"reexportEntry", unsafe.Sizeof(reexportEntry{}), 72},
		{"invocation", unsafe.Sizeof(invocation{}), 288},
	}
	for _, c := range checks {
		if c.got > c.bound {
			t.Errorf("%s actual size %d exceeds fileSummary.bytes() charge %d", c.name, c.got, c.bound)
		}
	}
}
