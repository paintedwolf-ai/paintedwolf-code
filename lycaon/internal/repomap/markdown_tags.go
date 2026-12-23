package repomap

import (
	"bytes"
	"math"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"
)

type mdHeading struct {
	parent     ast.Node
	level      int
	name       string
	firstLine  int
	headingEnd int
	startByte  int
}

// Markdown headings use the same block grammar as rendered documents.
func markdownTags(src []byte, scope FactScope) tagParseResult {
	lines := []int{0}
	for i, b := range src {
		if b == '\n' {
			lines = append(lines, i+1)
		}
	}
	doc := goldmark.New(goldmark.WithExtensions(extension.Table)).Parser().Parse(text.NewReader(src))
	var headings []mdHeading
	var out tagParseResult
	_ = ast.Walk(doc, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		heading, ok := node.(*ast.Heading)
		if !entering || !ok || heading.Lines().Len() == 0 {
			return ast.WalkContinue, nil
		}
		first := heading.Lines().At(0)
		last := heading.Lines().At(heading.Lines().Len() - 1)
		nameRange, valid := markdownSourceRange(lines, len(src), first.Start, last.Stop)
		if !valid {
			out.failure = &tsparse.Failure{Reason: "source_range", Language: "markdown", SourceBytes: len(src), Detail: "heading range lies outside the source"}
			return ast.WalkStop, nil
		}
		name := strings.TrimSpace(string(heading.Lines().Value(src)))
		// A heading of only control whitespace, such as "# \v", names nothing to outline.
		if name == "" {
			return ast.WalkSkipChildren, nil
		}
		start := lines[nameRange.StartPoint.Row]
		lastContent := last.Stop
		for lastContent > last.Start && (src[lastContent-1] == '\n' || src[lastContent-1] == '\r') {
			lastContent--
		}
		endRow := sort.Search(len(lines), func(i int) bool { return lines[i] > lastContent }) - 1
		// Setext headings include their underline; AST text segments exclude it.
		if !bytes.Contains(src[start:first.Start], []byte("#")) && endRow+1 < len(lines) {
			endRow++
		}
		end := len(src)
		if endRow+1 < len(lines) {
			end = lines[endRow+1]
		}
		span, valid := markdownSourceRange(lines, len(src), start, end)
		if !valid {
			out.failure = &tsparse.Failure{Reason: "source_range", Language: "markdown", SourceBytes: len(src), Detail: "heading range lies outside the source"}
			return ast.WalkStop, nil
		}
		out.facts.Tags = append(out.facts.Tags, gotreesitter.Tag{
			Kind: "definition.section", Name: name,
			Range: span, NameRange: nameRange,
		})
		if scope == DefinitionFacts {
			return ast.WalkSkipChildren, nil
		}
		firstLine, headingEnd := InclusiveLineSpan(start, end, int(span.StartPoint.Row), int(span.EndPoint.Row), int(span.EndPoint.Column))
		headings = append(headings, mdHeading{
			parent:     heading.Parent(),
			level:      heading.Level,
			name:       name,
			firstLine:  firstLine,
			headingEnd: headingEnd,
			startByte:  start,
		})
		return ast.WalkSkipChildren, nil
	})
	if out.failure != nil {
		return tagParseResult{failure: out.failure}
	}
	out.facts.Definitions = definitionSpans(out.facts.Tags)
	out.facts.HasTagger = true
	if len(headings) == 0 {
		return out
	}

	totalOccupied := markdownOccupiedLines(src, lines)
	containerEndCache := map[ast.Node]int{doc: totalOccupied}
	byParent := make(map[ast.Node][]mdHeading)
	var parentOrder []ast.Node
	for _, h := range headings {
		if _, seen := byParent[h.parent]; !seen {
			parentOrder = append(parentOrder, h.parent)
		}
		byParent[h.parent] = append(byParent[h.parent], h)
	}
	for _, parent := range parentOrder {
		endLine, ok := containerEndCache[parent]
		if !ok {
			endLine = markdownContainerLastLine(parent, src, lines, byParent[parent])
			containerEndCache[parent] = endLine
		}
		group := byParent[parent]
		for i, h := range group {
			secEnd := endLine
			for j := i + 1; j < len(group); j++ {
				if group[j].level <= h.level {
					secEnd = group[j].firstLine - 1
					break
				}
			}
			if secEnd < h.headingEnd {
				secEnd = h.headingEnd
			}
			endByte := len(src)
			if secEnd < len(lines) {
				endByte = lines[secEnd]
			}
			out.facts.Units = append(out.facts.Units, StructuralUnit{
				Kind:      "section",
				Name:      h.name,
				NameLine:  h.firstLine,
				FirstLine: h.firstLine,
				LastLine:  secEnd,
				StartByte: h.startByte,
				EndByte:   endByte,
				Named:     true,
			})
		}
	}
	units, overflow := normalizeStructuralUnits(out.facts.Units)
	if overflow {
		return tagParseResult{failure: unitLimit("markdown", len(src))}
	}
	out.facts.Units = units
	return out
}

func markdownOccupiedLines(src []byte, lines []int) int {
	if len(src) == 0 || len(lines) == 0 {
		return 0
	}
	if src[len(src)-1] == '\n' && len(lines) > 1 {
		return len(lines) - 1
	}
	return len(lines)
}

func markdownContainerLastLine(container ast.Node, src []byte, lines []int, headings []mdHeading) int {
	maxLine := 0
	for _, h := range headings {
		if h.headingEnd > maxLine {
			maxLine = h.headingEnd
		}
	}
	_ = ast.Walk(container, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering || n == container || n.Type() != ast.TypeBlock {
			return ast.WalkContinue, nil
		}
		segs := n.Lines()
		if segs == nil || segs.Len() == 0 {
			return ast.WalkContinue, nil
		}
		last := segs.At(segs.Len() - 1)
		lastContent := last.Stop
		for lastContent > last.Start && (src[lastContent-1] == '\n' || src[lastContent-1] == '\r') {
			lastContent--
		}
		row := sort.Search(len(lines), func(i int) bool { return lines[i] > lastContent }) - 1
		if row+1 > maxLine {
			maxLine = row + 1
		}
		return ast.WalkContinue, nil
	})
	if maxLine <= 0 {
		return markdownOccupiedLines(src, lines)
	}
	return maxLine
}

func markdownSourceRange(lines []int, sourceSize, start, end int) (gotreesitter.Range, bool) {
	if start < 0 || end < 0 || end < start || end > sourceSize || start > math.MaxUint32 || end > math.MaxUint32 {
		return gotreesitter.Range{}, false
	}
	point := func(offset int) (gotreesitter.Point, bool) {
		row := sort.Search(len(lines), func(i int) bool { return lines[i] > offset }) - 1
		if row < 0 || row > math.MaxUint32 {
			return gotreesitter.Point{}, false
		}
		column := offset - lines[row]
		if column < 0 || column > math.MaxUint32 {
			return gotreesitter.Point{}, false
		}
		return gotreesitter.Point{Row: uint32(row), Column: uint32(column)}, true
	}
	startPoint, startOK := point(start)
	endPoint, endOK := point(end)
	if !startOK || !endOK {
		return gotreesitter.Range{}, false
	}
	return gotreesitter.Range{
		StartByte: uint32(start), EndByte: uint32(end), StartPoint: startPoint, EndPoint: endPoint,
	}, true
}
