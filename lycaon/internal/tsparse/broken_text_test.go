package tsparse

import (
	"testing"

	"github.com/odvcencio/gotreesitter/grammars"

	"github.com/lycaon/lycaon/internal/testutil"
)

// The parser once accepted each of these texts as clean. Tree-sitter reports
// every one as broken. They come from gotreesitter's own test data.
func TestBrokenTextIsReportedAsBroken(t *testing.T) {
	for language, texts := range map[string][]string{
		"html": {
			"<a></a^>",
			"<html></html^>",
			"<html>/<body>Hello</body^></html>\n",
			"<html><bod\">Hello</body></html>\n",
			"<html><body>Hello</bo^y>:</html>\n",
			"<html><body>H}llo</boy></h!tml>\n",
			"<html><body>Hello /bod></html>\n",
			"<html><body>Hell</body>y></html>\n",
			"<html><bodyHello</body></html>\n",
			"<html> body>Hello</body></html>\n",
		},
		"javascript": {
			"function f() { return 1; }\nconst x = ()? => x + 1;\n",
			"function f()^{ return 1; }\nconstx = () => x + 1;\n",
			"const f = (a) => a + 1;\nclass  A { m() { return 1 } )}\n",
			"function f()&{ return 1; }\nconst x = () => x + 1;\n",
			"const f = (a) =. + + 1;\nclass A { m() { return 1 } }\n\n",
			"const f = (a) => a + 1;&\nclass A { m() { return 1 } }\n\n",
			"const f = (a) => a + 1;\nclass A ?{ m() { return 1 } }\n",
			"function f() { return 1; ^}\ncon\nconst x = () => x + 1;\n",
		},
		"swift": {
			"let v = x >> y>>",
			"letv = x >> \n",
		},
	} {
		entry := grammars.DetectLanguageByName(language)
		if entry == nil {
			t.Fatalf("no grammar for %s", language)
		}
		for _, text := range texts {
			tree, err := Parse(t.Context(), entry.Language(), []byte(text), Analysis)
			testutil.FailErr(t, "parse "+language, err)
			if !tree.RootNode().HasError() {
				t.Errorf("%s accepts %q", language, text)
			}
			tree.Release()
		}
	}
}
