package repomap

import (
	"bytes"

	"github.com/yuin/goldmark/ast"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

func askReader(reader text.Reader) {
	if bound, ok := reader.(*boundText); ok {
		bound.ask()
	}
}

func boundBlockReader(reader text.Reader, lines *text.Segments) text.Reader {
	block := text.NewBlockReader(reader.Source(), lines)
	if bound, ok := reader.(*boundText); ok {
		return &boundText{Reader: block, ctx: bound.ctx}
	}
	return block
}

var markdownLinkClosureOpts = text.FindClosureOptions{
	Nesting: false,
	Newline: true,
	Advance: true,
}

// markdownLinkRefTransformer removes CommonMark link reference definitions
// from a paragraph under the caller's context and compacts remaining lines in
// one linear pass. Link definitions are not inserted into the AST because
// heading extraction does not parse inline links.
type markdownLinkRefTransformer struct{}

func (markdownLinkRefTransformer) Transform(node *ast.Paragraph, reader text.Reader, _ parser.Context) {
	lines := node.Lines()
	source := reader.Source()
	block := boundBlockReader(reader, lines)
	var removes [][2]int
	for {
		askReader(reader)
		start, end := scanMarkdownLinkRefDef(block, source)
		if start < 0 {
			break
		}
		if start == end {
			end++
		}
		removes = append(removes, [2]int{start, end})
	}
	if len(removes) == 0 {
		return
	}
	kept := text.NewSegments()
	pos := 0
	total := lines.Len()
	for _, remove := range removes {
		askReader(reader)
		for i := pos; i < remove[0] && i < total; i++ {
			askReader(reader)
			kept.Append(lines.At(i))
		}
		if remove[1] > pos {
			pos = remove[1]
		}
	}
	for i := pos; i < total; i++ {
		askReader(reader)
		kept.Append(lines.At(i))
	}
	if kept.Len() == 0 {
		node.Parent().RemoveChild(node.Parent(), node)
		return
	}
	node.SetLines(kept)
}

func scanMarkdownLinkRefDef(block text.Reader, source []byte) (int, int) {
	block.SkipSpaces()
	line, _ := block.PeekLine()
	if line == nil {
		return -1, -1
	}
	startLine, _ := block.Position()
	width, pos := util.IndentWidth(line, 0)
	if width > 3 {
		return -1, -1
	}
	if width != 0 {
		pos++
	}
	if line[pos] != '[' {
		return -1, -1
	}
	block.Advance(pos + 1)
	segments, found := block.FindClosure('[', ']', markdownLinkClosureOpts)
	if !found || !markdownSegmentsHaveNonBlank(block, source, segments) {
		return -1, -1
	}
	if block.Peek() != ':' {
		return -1, -1
	}
	block.Advance(1)
	block.SkipSpaces()
	if !skipMarkdownLinkDestination(block) {
		return -1, -1
	}
	line, _ = block.PeekLine()
	isNewLine := line == nil || util.IsBlank(line)

	endLine, _ := block.Position()
	_, spaces, _ := block.SkipSpaces()
	opener := block.Peek()
	if opener != '"' && opener != '\'' && opener != '(' {
		if !isNewLine {
			return -1, -1
		}
		return startLine, endLine + 1
	}
	if spaces == 0 {
		return -1, -1
	}
	block.Advance(1)
	closer := opener
	if opener == '(' {
		closer = ')'
	}
	_, found = block.FindClosure(opener, closer, markdownLinkClosureOpts)
	if !found {
		if !isNewLine {
			return -1, -1
		}
		block.AdvanceLine()
		return startLine, endLine + 1
	}

	line, _ = block.PeekLine()
	if line != nil && !util.IsBlank(line) {
		if !isNewLine {
			return -1, -1
		}
		return startLine, endLine
	}

	endLine, _ = block.Position()
	return startLine, endLine + 1
}

func markdownSegmentsHaveNonBlank(block text.Reader, source []byte, segments *text.Segments) bool {
	for i := range segments.Len() {
		askReader(block)
		seg := segments.At(i)
		if !util.IsBlank(seg.Value(source)) {
			return true
		}
	}
	return false
}

func skipMarkdownLinkDestination(block text.Reader) bool {
	block.SkipSpaces()
	line, _ := block.PeekLine()
	if block.Peek() == '<' {
		for i := 1; i < len(line); i++ {
			c := line[i]
			if c == '\\' && i < len(line)-1 && util.IsPunct(line[i+1]) {
				i++
				continue
			}
			if c == '>' {
				block.Advance(i + 1)
				return true
			}
		}
		return false
	}
	opened := 0
	i := 0
	for i < len(line) {
		c := line[i]
		if c == '\\' && i < len(line)-1 && util.IsPunct(line[i+1]) {
			i += 2
			continue
		}
		if c == '(' {
			opened++
		} else if c == ')' {
			opened--
			if opened < 0 {
				break
			}
		} else if util.IsSpace(c) {
			break
		}
		i++
	}
	block.Advance(i)
	return i != 0
}

// markdownTableTransformer recognizes GFM tables under the caller's context so
// a delimiter line cannot turn a table into a setext heading. Table body cells
// never hold headings, so they need not be parsed into child nodes.
type markdownTableTransformer struct{}

func (markdownTableTransformer) Transform(node *ast.Paragraph, reader text.Reader, _ parser.Context) {
	lines := node.Lines()
	if lines.Len() < 2 {
		return
	}
	source := reader.Source()
	for i := 1; i < lines.Len(); i++ {
		askReader(reader)
		seg := lines.At(i)
		cols := markdownTableDelimiterCols(seg.Value(source))
		if cols == 0 {
			continue
		}
		if countMarkdownTableCells(lines.At(i-1), source) != cols {
			return
		}
		table := extast.NewTable()
		table.SetPos(node.Pos())
		node.Lines().SetSliced(0, i-1)
		node.Parent().InsertAfter(node.Parent(), node, table)
		if node.Lines().Len() == 0 {
			node.Parent().RemoveChild(node.Parent(), node)
		} else {
			last := node.Lines().At(i - 2)
			last.Stop--
			node.Lines().Set(i-2, last)
		}
		return
	}
}

func markdownTableDelimiterCols(line []byte) int {
	if w, _ := util.IndentWidth(line, 0); w > 3 {
		return 0
	}
	allSep := true
	for _, b := range line {
		if b != '-' {
			allSep = false
		}
		if !(util.IsSpace(b) || b == '-' || b == '|' || b == ':') {
			return 0
		}
	}
	if allSep {
		return 0
	}
	cols := bytes.Split(line, []byte{'|'})
	if util.IsBlank(cols[0]) {
		cols = cols[1:]
	}
	if len(cols) > 0 && util.IsBlank(cols[len(cols)-1]) {
		cols = cols[:len(cols)-1]
	}
	for _, col := range cols {
		if !isMarkdownTableAlignCell(col) {
			return 0
		}
	}
	return len(cols)
}

func isMarkdownTableAlignCell(col []byte) bool {
	trimmed := bytes.TrimSpace(col)
	if len(trimmed) > 0 && trimmed[0] == ':' {
		trimmed = trimmed[1:]
	}
	if len(trimmed) > 0 && trimmed[len(trimmed)-1] == ':' {
		trimmed = trimmed[:len(trimmed)-1]
	}
	if len(trimmed) == 0 {
		return false
	}
	for _, b := range trimmed {
		if b != '-' {
			return false
		}
	}
	return true
}

func countMarkdownTableCells(segment text.Segment, source []byte) int {
	segment = segment.TrimLeftSpace(source)
	segment = segment.TrimRightSpace(source)
	line := segment.Value(source)
	pos := 0
	limit := len(line)
	if len(line) > 0 && line[pos] == '|' {
		pos++
	}
	if len(line) > 0 && line[limit-1] == '|' {
		limit--
	}
	cells := 0
	for ; pos < limit; cells++ {
		closure := pos
		for ; closure < limit; closure++ {
			if line[closure] == '|' && (closure == 0 || line[closure-1] != '\\') {
				break
			}
		}
		pos = closure + 1
	}
	return cells
}
