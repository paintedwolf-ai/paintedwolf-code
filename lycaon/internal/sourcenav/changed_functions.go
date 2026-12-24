package sourcenav

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/odvcencio/gotreesitter"
)

// changedFunction is a function whose own text an edit changed, or that the
// edit removed.
type changedFunction struct {
	name string
	// line is where the edited file declares the function, or zero when the
	// edit removed it.
	line int
}

func (f changedFunction) removed() bool { return f.line == 0 }

// functionText is one function of a file with the text that is its own:
// without the functions inside it, which are listed by themselves.
type functionText struct {
	name string
	line int
	text string
}

// changedFunctions lists the functions that an edit changed or removed, in the
// order of the file before it. A new function and one that only moved are not
// among them. It reports false when a version of the file was not analyzed
// whole, because a function missing from it proves nothing.
func changedFunctions(ctx context.Context, edit api.FileEditSnapshot) ([]changedFunction, bool) {
	if edit.Before == nil {
		return nil, true
	}
	before, ok := functionTexts(ctx, edit.Path, *edit.Before)
	if !ok {
		return nil, false
	}
	var after []functionText
	if !edit.Deleted {
		if after, ok = functionTexts(ctx, edit.Path, edit.After); !ok {
			return nil, false
		}
	}
	// What is the same in both versions pairs off first, so that an overload
	// beside a changed one is not taken for it.
	var gone []functionText
	for _, f := range before {
		same := slices.IndexFunc(after, func(a functionText) bool { return a.name == f.name && a.text == f.text })
		if same < 0 {
			gone = append(gone, f)
			continue
		}
		after = slices.Delete(after, same, same+1)
	}
	changed := make([]changedFunction, 0, len(gone))
	for _, f := range gone {
		now := slices.IndexFunc(after, func(a functionText) bool { return a.name == f.name })
		if now < 0 {
			changed = append(changed, changedFunction{name: f.name})
			continue
		}
		changed = append(changed, changedFunction{name: f.name, line: after[now].line})
		after = slices.Delete(after, now, now+1)
	}
	return changed, true
}

// functionTexts reads the functions of one version of a file. It reports false
// when the file cannot be read as code or holds a syntax error, which can hide
// a function that is there.
func functionTexts(ctx context.Context, path, src string) ([]functionText, bool) {
	entry := filekind.Detect(ctx, filekind.DetectReq{Filename: path, HeadSample: []byte(src), Mode: filekind.DepthShallow}).Grammar
	if entry == nil {
		return nil, false
	}
	var functions []repomap.DefinitionSpan
	whole := false
	err := repomap.BorrowFacts(ctx, *entry, []byte(src), repomap.DefinitionFacts, func(tree *gotreesitter.Tree, facts repomap.TreeFacts) error {
		whole = syntaxhealth.AnalyzeWithTree(ctx, entry.Name, path, []byte(src), tsparse.Analysis, tree).Status == syntaxhealth.StatusClean
		functions = facts.Definitions
		return nil
	})
	if err != nil || !whole {
		return nil, false
	}
	functions = slices.DeleteFunc(functions, func(d repomap.DefinitionSpan) bool {
		switch d.Kind {
		case "function", "method", "constructor", "macro":
			return false
		}
		return true
	})
	slices.SortStableFunc(functions, func(a, b repomap.DefinitionSpan) int {
		return cmp.Or(cmp.Compare(a.StartByte, b.StartByte), cmp.Compare(b.EndByte, a.EndByte))
	})
	texts := make([]functionText, 0, len(functions))
	for i, f := range functions {
		var own strings.Builder
		at := f.StartByte
		for _, inner := range functions[i+1:] {
			if inner.StartByte >= f.EndByte {
				break
			}
			if inner.StartByte >= at {
				own.WriteString(src[at:inner.StartByte])
				at = inner.EndByte
			}
		}
		own.WriteString(src[at:f.EndByte])
		texts = append(texts, functionText{name: f.Name, line: f.NameLine, text: own.String()})
	}
	return texts, true
}
