package testutil

import (
	"testing"
	"unsafe"
)

func TestFillFieldsRefusesKindsItCannotFill(t *testing.T) {
	t.Parallel()
	for _, ptr := range []any{new(func()), new(chan int), new(complex128), new(uintptr), new(unsafe.Pointer)} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("FillFields(%T) left the value unset without refusing", ptr)
				}
			}()
			FillFields(ptr, "text")
		}()
	}
}
