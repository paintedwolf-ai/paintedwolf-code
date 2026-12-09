package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/odvcencio/gotreesitter"
)

type syntaxParser struct {
	language *gotreesitter.Language
	parser   *gotreesitter.Parser
}

func extractComments(engine syntaxParser, language string, src []byte, timeout time.Duration) ([]comment, bool, error) {
	engine.parser.SetTimeoutMicros(uint64(timeout.Microseconds()))
	return parseComments(engine, language, src)
}

func parseComments(engine syntaxParser, language string, src []byte) (comments []comment, timedOut bool, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			comments = nil
			timedOut = false
			err = fmt.Errorf("parser panic: %v", recovered)
		}
	}()
	tree, err := engine.parser.Parse(src)
	if err != nil {
		return nil, false, err
	}
	defer tree.Release()
	if tree.ParseStoppedEarly() {
		return nil, true, nil
	}

	var walk func(*gotreesitter.Node)
	walk = func(node *gotreesitter.Node) {
		if node == nil {
			return
		}
		kind := node.Type(engine.language)
		if text, ok := commentText(language, node, src); ok {
			start := node.StartPoint()
			comments = append(comments, comment{
				Language: language,
				Kind:     kind,
				StartRow: int(start.Row) + 1,
				StartCol: int(start.Column) + 1,
				Text:     text,
			})
			return
		}
		for i := 0; i < node.ChildCount(); i++ {
			walk(node.Child(i))
		}
	}
	walk(tree.RootNode())
	return comments, false, nil
}

// commentText reads a comment node: a named extra, which is how grammars
// declare comments, or for a markup grammar a node delimited by its declared
// comment block.
func commentText(language string, node *gotreesitter.Node, src []byte) (string, bool) {
	if node.IsExtra() && node.IsNamed() {
		return node.Text(src), true
	}
	syntax := lexicalSyntaxFor(language)
	if !syntax.markup {
		return "", false
	}
	text := node.Text(src)
	trimmed := strings.TrimSpace(text)
	for _, block := range syntax.blocks {
		if strings.HasPrefix(trimmed, block.start) && strings.HasSuffix(trimmed, block.end) {
			return text, true
		}
	}
	return "", false
}
