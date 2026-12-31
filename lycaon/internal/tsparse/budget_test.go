package tsparse

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/odvcencio/gotreesitter/grammars"

	"github.com/lycaon/lycaon/internal/testutil"
)

// What is done for a file before its parse takes from the same time.
func TestAFileHasOneBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lang := grammars.DetectLanguageByName("go").Language()
		ctx, stop, err := WithBudget(t.Context(), lang, Analysis)
		testutil.FailErr(t, "start a budget", err)
		defer stop()
		inner, done, err := WithBudget(ctx, lang, Validation)
		testutil.FailErr(t, "go on in it", err)
		done()
		deadline, _ := ctx.Deadline()
		limit := time.Until(deadline)
		time.Sleep(limit)
		synctest.Wait()

		tree, err := Parse(inner, lang, []byte("package p\n"), Validation)
		var failure *Failure
		if tree != nil || !errors.As(err, &failure) || failure.Reason != "timeout" || failure.TimeoutMS != limit.Milliseconds() || failure.Final() {
			t.Errorf("a file whose time is used up: %v", err)
		}
		if failure := CancellationFailure(inner, "go", 10); failure == nil || failure.Reason != "timeout" || failure.ElapsedMS != limit.Milliseconds() {
			t.Errorf("its end: %v", failure)
		}
	})
}
