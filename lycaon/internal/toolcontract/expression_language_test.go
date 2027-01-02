package toolcontract

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestExpressionHelpListsExactlyTheTermsOfItsKind(t *testing.T) {
	catalog, err := ReadOnlyLanguageV1()
	testutil.FailErr(t, "load catalog", err)
	kinds := 0
	for _, command := range catalog.Commands {
		if command.Expressions == nil {
			continue
		}
		for _, kind := range command.Expressions.Kinds {
			kinds++
			help, ok := command.Expressions.Help(kind.Name)
			if !ok {
				t.Fatalf("%s has no %s help", command.Name, kind.Name)
			}
			for _, term := range command.Expressions.Terms {
				if listed := strings.Contains(help, "\n"+term.Form+" "); listed != term.In(kind.Name) {
					t.Errorf("%s %s help lists %s = %v, want %v", command.Name, kind.Name, term.Names[0], listed, term.In(kind.Name))
				}
			}
		}
	}
	if kinds == 0 {
		t.Fatal("no command declares an expression language")
	}
}
