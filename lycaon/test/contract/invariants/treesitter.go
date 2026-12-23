package invariants

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

const treeSitterParseTimeout = 10 * time.Second

var grammarCache sync.Map // language name -> *gotreesitter.Language

// Grammar returns the compiled tree-sitter language for name (such as
// "typescript", "tsx", "python", or "rust").
func Grammar(name string) (*gotreesitter.Language, error) {
	if cached, ok := grammarCache.Load(name); ok {
		return cached.(*gotreesitter.Language), nil
	}
	entry := grammars.DetectLanguageByName(name)
	if entry == nil {
		return nil, fmt.Errorf("unknown tree-sitter grammar %q", name)
	}
	lang := entry.Language()
	if lang == nil {
		return nil, fmt.Errorf("tree-sitter grammar %q returned nil language", name)
	}
	actual, _ := grammarCache.LoadOrStore(name, lang)
	return actual.(*gotreesitter.Language), nil
}

// ParseTreeSitter parses src with the named tree-sitter grammar under a bounded
// timeout. Callers must call tree.Release() when done.
func ParseTreeSitter(langName string, src []byte) (*gotreesitter.Tree, *gotreesitter.Language, error) {
	lang, err := Grammar(langName)
	if err != nil {
		return nil, nil, err
	}
	tree, err := tsparse.ParseWithin(context.Background(), lang, src, treeSitterParseTimeout)
	if err != nil {
		return nil, nil, err
	}
	if tree == nil || tree.RootNode() == nil {
		if tree != nil {
			tree.Release()
		}
		return nil, nil, fmt.Errorf("parse %s: empty syntax tree", langName)
	}
	return tree, lang, nil
}
