package yqlib

import (
	"regexp"
	"strings"
)

// Reserve, when set, is told what an expression is about to hold: a new node,
// or bytes of text, with a nil node. It ends the evaluation by panicking; its
// caller recovers. It is unset while a caller reads input it accounts for
// itself.
var Reserve func(node *CandidateNode, bytes int)

func newNode(n CandidateNode) *CandidateNode {
	node := &n
	if Reserve != nil {
		Reserve(node, 0)
	}
	return node
}

func reserveText(bytes int) {
	if Reserve != nil {
		Reserve(nil, bytes)
	}
}

// reserveSubstitution allows for the text that replaces every match, in which
// each reference is at most the match itself.
func reserveSubstitution(original string, regex *regexp.Regexp, replacement string) {
	if Reserve == nil {
		return
	}
	references := strings.Count(replacement, "$")
	reserveText(len(original))
	regex.ReplaceAllStringFunc(original, func(match string) string {
		reserveText(len(replacement) + references*len(match))
		return ""
	})
}

// reserveDecoded allows for the nodes that text can be decoded to, which its
// delimiters bound.
func reserveDecoded(text string) {
	if Reserve == nil {
		return
	}
	reserveText(len(text))
	for i := range len(text) {
		if strings.IndexByte(",:\n[{<-=", text[i]) >= 0 {
			Reserve(&CandidateNode{}, 0)
		}
	}
}
