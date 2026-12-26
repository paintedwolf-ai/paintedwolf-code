package store

import (
	"errors"
	"fmt"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPromptSubmissionFailureFromError(t *testing.T) {
	if got := PromptSubmissionFailureFromError(nil); got != (PromptSubmissionFailure{}) {
		t.Fatalf("nil error produced %+v, want zero value", got)
	}
	fdErr := fmt.Errorf("open journal: %w", syscall.EMFILE)
	if got := PromptSubmissionFailureFromError(fdErr); got.Code != string(api.NoticeCodePromptFileLimit) || got.Message != fdErr.Error() {
		t.Fatalf("EMFILE error produced %+v, want code %s", got, api.NoticeCodePromptFileLimit)
	}
	codedErr := noticeerr.WithCode(errors.New("ceiling reached"), api.NoticeCodeSessionSpendCeilingReached)
	if got := PromptSubmissionFailureFromError(codedErr); got.Code != string(api.NoticeCodeSessionSpendCeilingReached) || got.Message != codedErr.Error() {
		t.Fatalf("coded error produced %+v, want code %s", got, api.NoticeCodeSessionSpendCeilingReached)
	}
	plainErr := errors.New("plain failure")
	if got := PromptSubmissionFailureFromError(plainErr); got.Code != "" || got.Message != plainErr.Error() {
		t.Fatalf("plain error produced %+v, want empty code", got)
	}
}
