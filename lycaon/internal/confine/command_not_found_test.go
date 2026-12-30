package confine

import (
	"errors"
	"testing"
)

func TestCommandNotFoundErrorMessage(t *testing.T) {
	err := &CommandNotFoundError{Name: "missing-bin"}
	if got := err.Error(); got != `command not found: "missing-bin"` {
		t.Fatalf("Error() = %q", got)
	}
	if !IsCommandNotFound(err) {
		t.Fatal("IsCommandNotFound direct")
	}
	if !IsCommandNotFound(errors.Join(errors.New("wrap"), err)) {
		t.Fatal("IsCommandNotFound wrapped")
	}
	if IsCommandNotFound(errors.New("other")) {
		t.Fatal("false positive")
	}
}
