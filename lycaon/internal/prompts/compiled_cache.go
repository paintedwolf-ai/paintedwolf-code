package prompts

import (
	"context"
	"fmt"
	"strings"

	"github.com/flosch/pongo2/v6"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/scopedstore"
	"golang.org/x/sync/singleflight"
)

type compiledPrompt struct {
	template   *pongo2.Template
	kickInputs map[string]struct{}
}

var compiledPrompts = scopedstore.New[*compiledPrompt](64)
var compilingPrompts singleflight.Group

// compiledTemplate reuses only immutable source graphs. Execution data and
// rendered output remain private to each call.
func (e *FileTemplateEngine) compiledTemplate(ctx context.Context, ref string) (*compiledPrompt, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e.Revision() == "" {
		tpl, _, err := e.compileTemplate(ref)
		return tpl, err
	}
	key := e.Revision() + "\x00" + ref
	if tpl, ok := compiledPrompts.Load(key); ok {
		return tpl, nil
	}
	result := compilingPrompts.DoChan(key, func() (any, error) {
		if tpl, ok := compiledPrompts.Load(key); ok {
			return tpl, nil
		}
		tpl, size, err := e.compileTemplate(ref)
		if err == nil && size <= 256<<10 {
			compiledPrompts.Store(key, tpl)
		}
		return tpl, err
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-result:
		if result.Err != nil {
			return nil, result.Err
		}
		tpl, ok := result.Val.(*compiledPrompt)
		if !ok {
			return nil, fmt.Errorf("invalid compiled prompt")
		}
		return tpl, nil
	}
}

func (e *FileTemplateEngine) compileTemplate(ref string) (*compiledPrompt, int, error) {
	loader := newLayeredLoader(e.layers, e.registered)
	ref, err := loader.Preflight(ref)
	if err != nil {
		return nil, 0, err
	}
	// The compiled set needs only its preflighted graph, not the entire overlay.
	loader.layers, loader.registered = PromptLayers{}, nil
	size := 0
	for _, source := range loader.sources {
		size += len(source)
	}
	set, err := pongoplain.NewSet("lycaon-prompts", loader, pongoplain.Composed)
	if err != nil {
		return nil, 0, err
	}
	tpl, err := set.FromCache(ref)
	pongoplain.NameTemplate(tpl, ref)
	compiled := &compiledPrompt{template: tpl}
	if err == nil && strings.HasPrefix(ref, KicksTemplatePrefix) {
		compiled.kickInputs = make(map[string]struct{})
		for _, source := range loader.sources {
			for _, selector := range pongoplain.VariableReferences(source) {
				root, _, _ := strings.Cut(selector, ".")
				compiled.kickInputs[root] = struct{}{}
			}
		}
	}
	return compiled, size, err
}
