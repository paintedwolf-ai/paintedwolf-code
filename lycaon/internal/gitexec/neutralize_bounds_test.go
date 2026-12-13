package gitexec

import (
	"reflect"
	"testing"
)

func TestInjectDiffDriverFlagsBounds(t *testing.T) {
	t.Parallel()

	// Negative: non-diff subcommands return args unchanged.
	statusArgs := []string{"status", "--short"}
	if got := injectDiffDriverFlags(statusArgs); !reflect.DeepEqual(got, statusArgs) {
		t.Fatalf("injectDiffDriverFlags(status) = %v, want %v", got, statusArgs)
	}

	// Negative: flags after '--' are pathspecs, not diff options, so flags are still injected before '--'.
	afterDash := injectDiffDriverFlags([]string{"diff", "--", "--no-ext-diff", "--no-textconv"})
	if len(afterDash) != 4+len(diffDriverFlags) {
		t.Fatalf("injectDiffDriverFlags(after --) = %v, want injected flags before --", afterDash)
	}

	// Positive control: 'diff HEAD' injects all diffDriverFlags once; re-running is idempotent.
	once := injectDiffDriverFlags([]string{"diff", "HEAD"})
	if len(once) != 2+len(diffDriverFlags) || once[0] != "diff" || once[len(once)-1] != "HEAD" {
		t.Fatalf("injectDiffDriverFlags(diff HEAD) = %v", once)
	}
	twice := injectDiffDriverFlags(once)
	if !reflect.DeepEqual(twice, once) {
		t.Fatalf("injectDiffDriverFlags not idempotent: once=%v twice=%v", once, twice)
	}
}
