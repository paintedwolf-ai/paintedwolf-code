package repomap

import (
	"bytes"
	"context"
	"math"
	"sort"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// markdownBlocks finds the blocks of a rendered document. Headings need nothing
// of what is inside a line; our own paragraph transformers handle link
// reference definitions and GFM tables in linear time under the caller's limit,
// and heading parsers record surviving headings directly so post-parse inline
// walking never runs.
var markdownBlocks = sync.OnceValue(func() parser.Parser {
	md := goldmark.New(goldmark.WithParser(parser.NewParser(
		parser.WithBlockParsers(
			util.Prioritized(markdownHeadingParser{parser.NewSetextHeadingParser()}, 100),
			util.Prioritized(parser.NewThematicBreakParser(), 200),
			util.Prioritized(markdownListParser{parser.NewListParser()}, 300),
			util.Prioritized(parser.NewListItemParser(), 400),
			util.Prioritized(parser.NewCodeBlockParser(), 500),
			util.Prioritized(markdownHeadingParser{parser.NewATXHeadingParser()}, 600),
			util.Prioritized(parser.NewFencedCodeBlockParser(), 700),
			util.Prioritized(parser.NewBlockquoteParser(), 800),
			util.Prioritized(parser.NewHTMLBlockParser(), 900),
			util.Prioritized(parser.NewParagraphParser(), 1000),
		),
		parser.WithParagraphTransformers(
			util.Prioritized(markdownLinkRefTransformer{}, 100),
			util.Prioritized(markdownTableTransformer{}, 200),
		),
	)))
	return md.Parser()
})

type markdownHeadingParser struct {
	parser.BlockParser
}

func (p markdownHeadingParser) Close(node ast.Node, reader text.Reader, pc parser.Context) {
	p.BlockParser.Close(node, reader, pc)
	if node.Parent() != nil {
		if h, ok := node.(*ast.Heading); ok {
			if bt, ok := reader.(*boundText); ok {
				bt.headings = append(bt.headings, h)
			}
		}
	}
}

type markdownListParser struct {
	parser.BlockParser
}

func (markdownListParser) Close(_ ast.Node, reader text.Reader, _ parser.Context) {
	askReader(reader)
}

// boundText is a text that is read no further once ctx has ended, and stops
// goldmark right after block parsing before its unbounded inline walk begins.
type boundText struct {
	text.Reader
	ctx        context.Context
	atEOF      bool
	blocksDone bool
	headings   []*ast.Heading
}

type textEnded struct{}
type parseBlocksDone struct{}

func (r *boundText) ask() {
	if r.ctx.Err() != nil {
		panic(textEnded{})
	}
}

func (r *boundText) Source() []byte {
	r.ask()
	if r.blocksDone {
		panic(parseBlocksDone{})
	}
	return r.Reader.Source()
}

func (r *boundText) PeekLine() ([]byte, text.Segment) {
	r.ask()
	line, seg := r.Reader.PeekLine()
	if line == nil {
		r.atEOF = true
	}
	return line, seg
}

func (r *boundText) LineOffset() int {
	r.ask()
	return r.Reader.LineOffset()
}

func (r *boundText) AdvanceLine() {
	r.Reader.AdvanceLine()
	if r.atEOF {
		r.blocksDone = true
	}
}

func (r *boundText) SetPosition(line int, pos text.Segment) {
	r.atEOF = false
	r.blocksDone = false
	r.Reader.SetPosition(line, pos)
}

func (r *boundText) SkipBlankLines() (text.Segment, int, bool) {
	lines := 0
	for {
		line, seg := r.PeekLine()
		if line == nil {
			r.blocksDone = true
			return seg, lines, false
		}
		if util.IsBlank(line) {
			lines++
			r.Reader.AdvanceLine()
		} else {
			return seg, lines, true
		}
	}
}

func (r *boundText) SkipSpaces() (text.Segment, int, bool) {
	chars := 0
	for {
		line, seg := r.PeekLine()
		if line == nil {
			return seg, chars, false
		}
		for i, c := range line {
			if util.IsSpace(c) {
				chars++
				r.Advance(1)
				continue
			}
			return seg.WithStart(seg.Start + i + 1), chars, true
		}
	}
}

func (r *boundText) FindClosure(opener, closer byte, opts text.FindClosureOptions) (*text.Segments, bool) {
	opened := 1
	closed := false
	orgLine, orgPos := r.Position()
	var ret *text.Segments

	for {
		bs, seg := r.PeekLine()
		if bs == nil {
			break
		}
		for i := 0; i < len(bs); i++ {
			c := bs[i]
			if c == '\\' && i < len(bs)-1 && util.IsPunct(bs[i+1]) {
				i++
				continue
			}
			if c == closer {
				opened--
				if opened == 0 {
					if ret == nil {
						ret = text.NewSegments()
					}
					ret.Append(seg.WithStop(seg.Start + i - seg.Padding))
					r.Advance(i + 1)
					closed = true
					goto done
				}
			} else if c == opener {
				if !opts.Nesting {
					goto done
				}
				opened++
			}
		}
		if !opts.Newline {
			break
		}
		r.Reader.AdvanceLine()
		if ret == nil {
			ret = text.NewSegments()
		}
		ret.Append(seg)
	}
done:
	if !opts.Advance {
		r.SetPosition(orgLine, orgPos)
	}
	if closed {
		return ret, true
	}
	return nil, false
}

// markdownHeadings returns headings in document order, or stopped=true when ctx ended first.
func markdownHeadings(ctx context.Context, src []byte) (headings []*ast.Heading, stopped bool) {
	bt := &boundText{Reader: text.NewReader(src), ctx: ctx}
	defer func() {
		switch recovered := recover(); recovered {
		case nil, any(parseBlocksDone{}):
			headings = bt.headings
		case any(textEnded{}):
			headings = nil
			stopped = true
		default:
			panic(recovered)
		}
	}()
	markdownBlocks().Parse(bt)
	return bt.headings, false
}

func markdownLineStarts(src []byte) []int {
	lines := []int{0}
	for i, b := range src {
		if b == '\n' {
			lines = append(lines, i+1)
		}
	}
	return lines
}

func markdownTags(ctx context.Context, src []byte) tagParseResult {
	if failure := tsparse.CancellationFailure(ctx, "markdown", len(src)); failure != nil {
		return tagParseResult{failure: failure}
	}
	headings, stopped := markdownHeadings(ctx, src)
	if stopped {
		return tagParseResult{failure: tsparse.CancellationFailure(ctx, "markdown", len(src))}
	}
	var lines []int
	var out tagParseResult
	for _, heading := range headings {
		if failure := tsparse.CancellationFailure(ctx, "markdown", len(src)); failure != nil {
			return tagParseResult{failure: failure}
		}
		if heading.Lines().Len() == 0 {
			continue
		}
		if lines == nil {
			lines = markdownLineStarts(src)
		}
		first := heading.Lines().At(0)
		last := heading.Lines().At(heading.Lines().Len() - 1)
		nameRange, valid := markdownSourceRange(lines, len(src), first.Start, last.Stop)
		if !valid {
			return tagParseResult{failure: &tsparse.Failure{Reason: "source_range", Language: "markdown", SourceBytes: len(src), Detail: "heading range lies outside the source"}}
		}
		name := strings.TrimSpace(string(heading.Lines().Value(src)))
		// A heading of only control whitespace, such as "# \v", names nothing to outline.
		if name == "" {
			continue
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
			return tagParseResult{failure: &tsparse.Failure{Reason: "source_range", Language: "markdown", SourceBytes: len(src), Detail: "heading range lies outside the source"}}
		}
		out.facts.Tags = append(out.facts.Tags, gotreesitter.Tag{
			Kind: "definition.section", Name: name,
			Range: span, NameRange: nameRange,
		})
	}
	if failure := tsparse.CancellationFailure(ctx, "markdown", len(src)); failure != nil {
		return tagParseResult{failure: failure}
	}
	out.facts.Definitions = definitionSpans(out.facts.Tags, len(src))
	out.facts.HasTagger = true
	return out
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
