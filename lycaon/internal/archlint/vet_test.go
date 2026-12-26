package archlint_test

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/tools/go/analysis"

	"github.com/lycaon/lycaon/internal/archlint"
	"github.com/lycaon/lycaon/internal/archlint/analyzers"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestVetKeysFindingsBySymbolAndAnalyzer(t *testing.T) {
	got, err := archlint.Vet("testdata/vetmod", []string{"./..."}, analyzers.All())
	testutil.FailErr(t, "archlint.Vet failed", err)
	if len(got) != 1 {
		t.Fatalf("findings = %+v, want one forward", got)
	}
	f := got[0]
	if f.Kind != "reexport" || f.Key != "example.com/vetmod/a: Lower forwards to strings.ToLower" || f.Pos != "a/a.go:5:6" {
		t.Fatalf("finding = %+v", f)
	}
	if _, err := archlint.Vet("testdata/missing", []string{"./..."}, analyzers.All()); err == nil {
		t.Fatal("an unloadable directory must fail")
	}
	if _, err := archlint.Vet("testdata/vetbroken", []string{"./..."}, analyzers.All()); err == nil {
		t.Fatal("a package that does not type-check must fail")
	}
	if _, err := archlint.Vet("testdata/vetmod", []string{"./..."}, []*analysis.Analyzer{{Name: "invalid", Doc: "has no Run"}}); err == nil {
		t.Fatal("an invalid analyzer must fail")
	}
	if _, err := archlint.Vet("testdata/vetmod", []string{"./..."}, []*analysis.Analyzer{{
		Name:      "withfacts",
		Doc:       "declares facts",
		Run:       func(*analysis.Pass) (any, error) { return nil, nil },
		FactTypes: []analysis.Fact{(*testFact)(nil)},
	}}); err == nil {
		t.Fatal("an analyzer declaring FactTypes must fail")
	}
}

type testFact struct{}

func (*testFact) AFact() {}

// A working directory reached through a symlink keeps its logical spelling in
// PWD, while go list reports symlink-resolved file names.
func TestVetPositionsStayRelativeUnderASymlinkedWorkingDirectory(t *testing.T) {
	testdata, err := filepath.Abs("testdata")
	testutil.FailErr(t, "resolve testdata", err)
	link := filepath.Join(t.TempDir(), "link")
	testutil.FailErr(t, "link testdata", os.Symlink(testdata, link))
	t.Chdir(link)
	got, err := archlint.Vet("vetmod", []string{"./..."}, analyzers.All())
	testutil.FailErr(t, "archlint.Vet failed", err)
	if len(got) != 1 || got[0].Pos != "a/a.go:5:6" {
		t.Fatalf("findings = %+v, want one forward at a/a.go:5:6", got)
	}
}
