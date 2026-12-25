package syntaxhealth

import (
	"context"
	"strings"
	"testing"
)

// askedContext counts how often a reader asks whether to go on.
type askedContext struct {
	context.Context
	asked int
}

func (c *askedContext) Err() error {
	c.asked++
	return c.Context.Err()
}

// Text is corrected in steps that grow with it, and each step can be the last.
func TestCorrectingATextGrowsWithIt(t *testing.T) {
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	for _, language := range []string{"css", "html"} {
		for _, before := range []string{"", "@import url(a) ", "@media ", "a {", "<p "} {
			for _, unit := range []string{"foo(", "foo(a;", "foo(\"a", "(", "(a<", "/*", "\"", "&", "& ", "@container a (", "<?", "<?php >", "<!--", "<script ", "<style></"} {
				steps := func(n int) int {
					ctx := &askedContext{Context: t.Context()}
					correctedText(ctx, language, []byte(before+strings.Repeat(unit, n)))
					return ctx.asked
				}
				if once, twice := steps(1000), steps(2000); twice > 5*once/2+10 {
					t.Errorf("%s %q %q: %d steps, and %d for twice the text", language, before, unit, once, twice)
				}
				stopped := &askedContext{Context: ended}
				correctedText(stopped, language, []byte(before+strings.Repeat(unit, 1000)))
				if stopped.asked > 2 {
					t.Errorf("%s %q %q: went on for %d steps after the end", language, before, unit, stopped.asked)
				}
			}
		}
	}
}
