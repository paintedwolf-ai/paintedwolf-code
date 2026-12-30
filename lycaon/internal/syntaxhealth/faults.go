package syntaxhealth

import (
	"bytes"
	"context"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/odvcencio/gotreesitter"
)

type fault struct {
	node       *gotreesitter.Node
	from, to   gotreesitter.Point
	start, end int
	kind       string
}

func faultAt(node *gotreesitter.Node, kind string) fault {
	return fault{
		node: node, from: node.StartPoint(), to: node.EndPoint(),
		start: int(node.StartByte()), end: int(node.EndByte()), kind: kind,
	}
}

// foundFaults is what a tree says of the text that it could not read: the
// innermost faults, and the line where the first of all begins.
type foundFaults struct {
	found []fault
	line  int
}

// treeFaults is the one walk that decides whether a tree is whole. It keeps its
// own stack, since broken text can nest as deep as it is long.
func treeFaults(ctx context.Context, root *gotreesitter.Node, lang *gotreesitter.Language, src []byte) foundFaults {
	type visit struct {
		node           *gotreesitter.Node
		next           int
		faulty, within bool
	}
	var out foundFaults
	var open []visit
	lineEnds := 0
	enter := func(node *gotreesitter.Node) {
		faulty := node.IsError() || node.IsMissing()
		if faulty && onlyLineEnd(node, lang, src) {
			lineEnds++
			faulty = false
		}
		if faulty && out.line == 0 {
			out.line = int(node.StartPoint().Row) + 1
		}
		open = append(open, visit{node: node, faulty: faulty})
	}
	enter(root)
	for len(open) > 0 && len(out.found) < maxCollectedFaults && ctx.Err() == nil {
		top := &open[len(open)-1]
		if top.next < top.node.ChildCount() {
			top.next++
			if child := top.node.Child(top.next - 1); child != nil {
				enter(child)
			}
			continue
		}
		done := *top
		open = open[:len(open)-1]
		if done.faulty && !done.within {
			kind := DiagnosticError
			if done.node.IsMissing() {
				kind = DiagnosticMissing
			}
			out.found = append(out.found, faultAt(done.node, kind))
		}
		if len(open) > 0 && (done.faulty || done.within) {
			open[len(open)-1].within = true
		}
	}
	if out.line == 0 && lineEnds == 0 && root.HasErrorOrMissing() {
		hidden := hiddenFault(root, src)
		out = foundFaults{found: []fault{hidden}, line: int(hidden.from.Row) + 1}
	}
	return out
}

// hiddenFault stands for a fault that the tree knows of and no node shows. It
// is the text behind the tree, or the place where the tree begins.
func hiddenFault(root *gotreesitter.Node, src []byte) fault {
	item := faultAt(root, DiagnosticError)
	if end := min(item.end, len(src)); len(bytes.TrimSpace(src[end:])) > 0 {
		item.from, item.start, item.end = item.to, end, len(src)
		return item
	}
	item.to, item.end = item.from, item.start
	return item
}

// onlyLineEnd reports a missing part that is just the line end behind the last
// line, which some grammars ask for and no language does.
func onlyLineEnd(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) bool {
	return node.IsMissing() && node.Type(lang) == "\n" && len(bytes.TrimSpace(src[min(int(node.StartByte()), len(src)):])) == 0
}

// eachNode visits a tree until ctx ends.
func eachNode(ctx context.Context, root *gotreesitter.Node, visit func(*gotreesitter.Node)) {
	gotreesitter.Walk(root, func(node *gotreesitter.Node, _ int) gotreesitter.WalkAction {
		if ctx.Err() != nil {
			return gotreesitter.WalkStop
		}
		if node != nil {
			visit(node)
		}
		return gotreesitter.WalkContinue
	})
}

func faultBurden(faults []fault) Burden {
	spans := make([][2]int, 0, len(faults))
	for _, item := range faults {
		start, end := item.start, item.end
		if end <= start {
			end = start + 1
		}
		spans = append(spans, [2]int{start, end})
	}
	sort.Slice(spans, func(i, j int) bool {
		if spans[i][0] == spans[j][0] {
			return spans[i][1] < spans[j][1]
		}
		return spans[i][0] < spans[j][0]
	})
	covered := 0
	for i := 0; i < len(spans); {
		start, end := spans[i][0], spans[i][1]
		i++
		for i < len(spans) && spans[i][0] <= end {
			if spans[i][1] > end {
				end = spans[i][1]
			}
			i++
		}
		covered += end - start
	}
	return Burden{SpanBytes: covered, Faults: len(faults)}
}

func buildDiagnostics(faults []fault, src []byte, language *gotreesitter.Language) ([]Diagnostic, bool) {
	lines := strings.Split(string(src), "\n")
	all := make([]Diagnostic, 0, len(faults))
	for _, item := range faults {
		row := int(item.from.Row) + 1
		var snippet string
		if row >= 1 && row <= len(lines) {
			snippet = runeclamp.Clamp(strings.TrimSpace(lines[row-1]), syntaxSnippetMaxLen)
		}
		all = append(all, Diagnostic{
			Row: row, Col: int(item.from.Column) + 1,
			EndRow: int(item.to.Row) + 1, EndCol: int(item.to.Column) + 1,
			StartByte: item.start, EndByte: item.end,
			Snippet: snippet, Kind: item.kind, NodeType: item.node.Type(language),
		})
	}
	out, truncated := SelectDiagnostics(all)
	return out, truncated || len(faults) >= maxCollectedFaults
}

// SelectDiagnostics keeps the most local error per line within one document's
// limit, including errors in embedded scripts. It reorders all in place.
func SelectDiagnostics(all []Diagnostic) ([]Diagnostic, bool) {
	sort.SliceStable(all, func(i, j int) bool {
		leftSpan := all[i].EndByte - all[i].StartByte
		rightSpan := all[j].EndByte - all[j].StartByte
		if leftSpan == rightSpan {
			if all[i].Row == all[j].Row {
				return all[i].Col < all[j].Col
			}
			return all[i].Row < all[j].Row
		}
		return leftSpan < rightSpan
	})
	all = dedupeDiagnosticRows(all)
	truncated := len(all) > maxDiagnostics
	if len(all) > maxDiagnostics {
		all = all[:maxDiagnostics]
	}
	return all, truncated
}

func dedupeDiagnosticRows(in []Diagnostic) []Diagnostic {
	seen := make(map[int]struct{}, len(in))
	out := in[:0]
	for _, item := range in {
		if _, exists := seen[item.Row]; exists {
			continue
		}
		seen[item.Row] = struct{}{}
		out = append(out, item)
	}
	return out
}
