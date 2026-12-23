package repomap

import (
	"strconv"
	"strings"

	"github.com/odvcencio/gotreesitter"
)

// nodeRun is what a grammar path leads to: one node, or the neighbours from
// first to last.
type nodeRun struct {
	first *gotreesitter.Node
	last  *gotreesitter.Node
}

// locate follows a path of the grammar support catalog from node.
func locate(lang *gotreesitter.Language, node *gotreesitter.Node, path string) (nodeRun, bool) {
	run := nodeRun{node, node}
	anywhere := false
	for step := range strings.SplitSeq(path, "/") {
		if step == "" {
			anywhere = true
			continue
		}
		if anywhere {
			found := findWithin(lang, run.first, step)
			run, anywhere = nodeRun{found, found}, false
		} else {
			run = takeStep(lang, run.first, step)
		}
		if run.first == nil {
			return nodeRun{}, false
		}
	}
	return run, true
}

func takeStep(lang *gotreesitter.Language, node *gotreesitter.Node, step string) nodeRun {
	axis, name, hasAxis := strings.Cut(step, "::")
	if !hasAxis {
		child := namedPart(lang, node, step)
		return nodeRun{child, child}
	}
	switch axis {
	case "prev", "next":
		move := (*gotreesitter.Node).NextSibling
		if axis == "prev" {
			move = (*gotreesitter.Node).PrevSibling
		}
		near := move(node)
		for near != nil && !near.IsNamed() {
			near = move(near)
		}
		if near != nil && near.Type(lang) == name {
			return nodeRun{near, near}
		}
	case "after":
		mark := namedPart(lang, node, name)
		count := int(node.NamedChildCount())
		if mark != nil && count > 0 && node.NamedChild(count-1) != mark {
			first := mark.NextSibling()
			for first != nil && !first.IsNamed() {
				first = first.NextSibling()
			}
			if first != nil {
				return nodeRun{first, node.NamedChild(count - 1)}
			}
		}
	}
	return nodeRun{}
}

// namedPart is the child in the field called name, else the first child of that
// kind; "kind[2]" is the second.
func namedPart(lang *gotreesitter.Language, node *gotreesitter.Node, name string) *gotreesitter.Node {
	kind, index, _ := strings.Cut(strings.TrimSuffix(name, "]"), "[")
	nth, err := strconv.Atoi(index)
	if err != nil {
		nth = 1
		if child := node.ChildByFieldName(kind, lang); child != nil {
			return child
		}
	}
	for i := range int(node.NamedChildCount()) {
		if child := node.NamedChild(i); child.Type(lang) == kind {
			if nth--; nth == 0 {
				return child
			}
		}
	}
	return nil
}

// findWithin is the first node of kind name at or below node, or the first part
// of that name.
func findWithin(lang *gotreesitter.Language, node *gotreesitter.Node, name string) *gotreesitter.Node {
	if node.Type(lang) == name {
		return node
	}
	if part := namedPart(lang, node, name); part != nil {
		return part
	}
	for i := range int(node.NamedChildCount()) {
		if found := findWithin(lang, node.NamedChild(i), name); found != nil {
			return found
		}
	}
	return nil
}

// textAt is the text a path leads to, on one line.
func textAt(lang *gotreesitter.Language, node *gotreesitter.Node, path string, src []byte) string {
	run, ok := locate(lang, node, path)
	if !ok || int(run.last.EndByte()) > len(src) {
		return ""
	}
	return strings.Join(strings.Fields(string(src[run.first.StartByte():run.last.EndByte()])), " ")
}
