package yqlib

import (
	"regexp"
	"strings"
	"unsafe"
)

const nodeBytes = int(unsafe.Sizeof(CandidateNode{}))

// Memory accounts for what one evaluation holds. Reserve is told of a new
// node, or of bytes with a nil node, before the evaluation holds them; it
// refuses by panicking, and the caller of the evaluation recovers. A nil
// Memory accounts for nothing.
//
// Every node an evaluation works on names its account, and copies and children
// inherit it, so evaluations that run at once share nothing.
type Memory struct {
	Reserve func(node *CandidateNode, bytes int)
}

func (m *Memory) reserve(bytes int) {
	if m != nil {
		m.Reserve(nil, bytes)
	}
}

// Own puts a decoded document in the account without reserving it.
func (m *Memory) Own(document *CandidateNode) {
	document.memory = m
	for _, child := range document.Content {
		m.Own(child)
	}
}

// adopt reserves a tree that was built outside the account.
func (m *Memory) adopt(node *CandidateNode) *CandidateNode {
	if m == nil || node == nil || node.memory != nil {
		return node
	}
	node.memory = m
	m.Reserve(node, 0)
	for _, child := range node.Content {
		m.adopt(child)
	}
	return node
}

func (m *Memory) adoptAll(context Context) {
	if m == nil || context.MatchingNodes == nil {
		return
	}
	for el := context.MatchingNodes.Front(); el != nil; el = el.Next() {
		m.adopt(el.Value.(*CandidateNode))
	}
}

// reserveMatches allows for what each match of a pattern adds.
func (m *Memory) reserveMatches(text string, regex *regexp.Regexp, added func(match string) int) {
	if m == nil {
		return
	}
	regex.ReplaceAllStringFunc(text, func(match string) string {
		m.reserve(added(match))
		return ""
	})
}

// reserveEncoded allows for the text of a node: each line is indented once for
// every level above it.
func (m *Memory) reserveEncoded(node *CandidateNode, indent, depth int) {
	if m == nil {
		return
	}
	m.reserve(2*len(node.Value) + (depth+1)*(max(indent, 0)+1))
	for _, child := range node.Content {
		m.reserveEncoded(child, indent, depth+1)
	}
}

// reserveDecoded allows for the nodes that text can be decoded to, which its
// delimiters bound.
func (m *Memory) reserveDecoded(text string, format *Format) {
	if m == nil {
		return
	}
	delimiters := ",:\n[{<-="
	if format != YamlFormat && format != JSONFormat {
		delimiters += ".\t"
	}
	nodes := 1
	for i := range len(text) {
		if strings.IndexByte(delimiters, text[i]) >= 0 {
			nodes++
		}
	}
	m.reserve(len(text) + nodes*nodeBytes)
}
