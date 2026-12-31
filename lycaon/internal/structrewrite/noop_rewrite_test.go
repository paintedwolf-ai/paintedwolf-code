package structrewrite

import (
	"bytes"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRewriteChangedReportsByteDifferenceOnly(t *testing.T) {
	src := []byte("package p\n\nfunc f(a int) { fmt.Println(a) }\n")

	noop, err := Run(t.Context(), Request{
		LangName: "go",
		Source:   src,
		Pattern:  `fmt.Println($A)`,
		Fix:      `fmt.Println($A)`,
	})
	testutil.FailErr(t, "no-op rewrite", err)
	if len(noop.Matches) != 1 {
		t.Fatalf("no-op matches = %d, want 1", len(noop.Matches))
	}
	if noop.Changed {
		t.Fatalf("identical replacement reported Changed=true: %q", noop.Rewritten)
	}
	if !bytes.Equal(noop.Rewritten, src) {
		t.Fatalf("no-op rewrite altered bytes: %q", noop.Rewritten)
	}

	changed, err := Run(t.Context(), Request{
		LangName: "go",
		Source:   src,
		Pattern:  `fmt.Println($A)`,
		Fix:      `log.Println($A)`,
	})
	testutil.FailErr(t, "real rewrite", err)
	if !changed.Changed || bytes.Equal(changed.Rewritten, src) {
		t.Fatalf("real rewrite = changed:%v rewritten:%q", changed.Changed, changed.Rewritten)
	}
}
