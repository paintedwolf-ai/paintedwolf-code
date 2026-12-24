package structmatch

import (
	"context"

	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
)

// request searches one source buffer for a pattern with $VAR and $$$VAR
// placeholders.
type request struct {
	langName string // grammar name; empty detects it from filename
	filename string
	source   []byte
	pattern  string
}

// ValidatePattern reports whether pattern compiles for the named grammar.
func ValidatePattern(ctx context.Context, langName, pattern string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = sourceAnalysisRecovered("pattern check", langName, 0, r)
		}
	}()
	lang, langName, err := resolveLanguage(langName, "")
	if err != nil {
		return err
	}
	_, err = compilePattern(ctx, lang, langName, pattern)
	return err
}

// search calls visit for every node that matches, in source order.
func search(ctx context.Context, req request, visit func(*gotreesitter.Node, *matchEnv)) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = sourceAnalysisRecovered("structural match", req.langName, len(req.source), r)
		}
	}()
	lang, langName, err := resolveLanguage(req.langName, req.filename)
	if err != nil {
		return err
	}
	pattern, err := compilePattern(ctx, lang, langName, req.pattern)
	if err != nil {
		return err
	}
	tree, err := tsparse.Parse(ctx, lang, req.source, tsparse.Analysis)
	if err != nil {
		return err
	}
	defer tree.Release()

	var walk func(n *gotreesitter.Node)
	walk = func(n *gotreesitter.Node) {
		if n == nil {
			return
		}
		env := newMatchEnv(lang, req.source)
		if matchNode(pattern.root, n, env) {
			visit(n, env)
		}
		for i := 0; i < n.ChildCount(); i++ {
			walk(n.Child(i))
		}
	}
	walk(tree.RootNode())
	return nil
}
