package contract

import (
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
)

func assertStructuredRejectCode(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected structured reject %s, got nil", want)
	}
	reject, ok := guidance.RefusalFromError(err)
	if !ok {
		t.Fatalf("expected typed guidance.Refusal (%s), got %T: %v", want, err, err)
	}
	if reject.Code().String() != want {
		t.Fatalf("reject.Code() = %q want %q", reject.Code().String(), want)
	}
}
