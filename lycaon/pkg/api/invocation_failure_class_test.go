package api

import "testing"

func TestCallerFaultFollowsDeclaredClass(t *testing.T) {
	for class, fault := range failureClassCallerFault {
		if got := (&InvocationFailure{Class: class}).CallerFault(); got != fault {
			t.Errorf("CallerFault for class %q = %t, want declared %t", class, got, fault)
		}
	}
	if !(*InvocationFailure)(nil).CallerFault() {
		t.Error("an outcome with no failure recorded must count as the caller's")
	}
	if !(&InvocationFailure{Class: "undeclared_class"}).CallerFault() {
		t.Error("an undeclared failure class must count toward repetition")
	}
}
