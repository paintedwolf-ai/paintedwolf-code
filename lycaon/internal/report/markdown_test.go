package report

import (
	"fmt"
	"strings"
	"testing"

	"github.com/johnfercher/go-tree/node"
	"github.com/johnfercher/maroto/v2/pkg/consts/fontstyle"
	"github.com/johnfercher/maroto/v2/pkg/core"
	"github.com/johnfercher/maroto/v2/pkg/core/entity"
	"github.com/johnfercher/maroto/v2/pkg/props"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestMdToRows_CommonNodes(t *testing.T) {
	md := strings.Join([]string{
		"# Title",
		"",
		"A paragraph with **bold** and *italic*.",
		"",
		"- item one",
		"- item two",
		"",
		"```go",
		"fmt.Println(1)",
		"```",
		"",
		"See [docs](https://example.com).",
	}, "\n")

	blocks := mdToBlocks(testMeasurer(t), md)
	if len(blocks) == 0 {
		t.Fatal("want blocks from synthesis markdown")
	}
	joined := joinRowValues(blocks)
	for _, want := range []string{"Title", "item one", "fmt.Println", "docs", "https://example.com"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("row text %q: want substring %q", joined, want)
		}
	}
}

func TestMdToBlocks_ListItemPreservesMultipleParagraphsWithSingleMarker(t *testing.T) {
	md := "- First paragraph in item.\n\n  ```go\n  fmt.Println(\"inside-list\")\n  ```\n\n  Second paragraph in item.\n"
	blocks := mdToBlocks(testMeasurer(t), md)
	joined := joinRowValues(blocks)
	firstIdx := strings.Index(joined, "First paragraph in item.")
	codeIdx := strings.Index(joined, `fmt.Println("inside-list")`)
	secondIdx := strings.Index(joined, "Second paragraph in item.")
	if firstIdx < 0 || codeIdx < 0 || secondIdx < 0 {
		t.Fatalf("missing list item child in %q (first=%d code=%d second=%d)", joined, firstIdx, codeIdx, secondIdx)
	}
	if !(firstIdx < codeIdx && codeIdx < secondIdx) {
		t.Fatalf("list item children out of order in %q (first=%d code=%d second=%d)", joined, firstIdx, codeIdx, secondIdx)
	}
	if count := strings.Count(joined, "•"); count != 1 {
		t.Fatalf("bullet marker count = %d, want 1 in %q", count, joined)
	}

	// Code block first, plus quote and table inside list items, all keep one marker each.
	mdBlocks := strings.Join([]string{
		"- ```go",
		"  codeFirst()",
		"  ```",
		"",
		"  After code.",
		"",
		"- > Quoted inside list.",
		"",
		"- | Col | Val |",
		"  | --- | --- |",
		"  | k1  | v1  |",
	}, "\n")
	joinedBlocks := joinRowValues(mdToBlocks(testMeasurer(t), mdBlocks))
	for _, want := range []string{"codeFirst()", "After code.", "Quoted inside list.", "Col", "Val", "k1", "v1"} {
		if !strings.Contains(joinedBlocks, want) {
			t.Fatalf("missing %q in %q", want, joinedBlocks)
		}
	}
	if count := strings.Count(joinedBlocks, "•"); count != 3 {
		t.Fatalf("bullet marker count = %d, want 3 in %q", count, joinedBlocks)
	}
}

type drawnText struct {
	rowIdx int
	text   string
	style  fontstyle.Type
	color  *props.Color
	x      float64
	width  float64
}

type recordingProvider struct {
	core.Provider
	rowIdx int
	drawn  []drawnText
}

func (p *recordingProvider) CreateRow(float64)                                       {}
func (p *recordingProvider) CreateCol(float64, float64, *entity.Config, *props.Cell) {}
func (p *recordingProvider) AddText(text string, cell *entity.Cell, prop *props.Text) {
	var st fontstyle.Type
	var col *props.Color
	if prop != nil {
		st = prop.Style
		col = prop.Color
	}
	var x, width float64
	if cell != nil {
		x = cell.X
		width = cell.Width
	}
	p.drawn = append(p.drawn, drawnText{rowIdx: p.rowIdx, text: text, style: st, color: col, x: x, width: width})
}

func TestMdToBlocks_QuotePreservesBlockChildrenAndProseStyle(t *testing.T) {
	md := strings.Join([]string{
		"> First quoted paragraph.",
		">",
		"> ```go",
		`> fmt.Println("inside-quote")`,
		"> ```",
		">",
		"> Second quoted paragraph.",
		">",
		"> - Quoted item one",
		"> - Quoted item two",
	}, "\n")

	blocks := mdToBlocks(testMeasurer(t), md)
	if len(blocks) == 0 {
		t.Fatal("want blocks from quoted markdown")
	}

	type renderedRow struct {
		rowIdx    int
		structure string
		fragments []drawnText
	}

	cfg := &entity.Config{MaxGridSize: gridSize}
	var rendered []renderedRow
	rowIdx := 0
	for _, blk := range blocks {
		for _, r := range blk.rows {
			rowIdx++
			rec := &recordingProvider{rowIdx: rowIdx}
			r.row.SetConfig(cfg)
			r.row.Render(rec, entity.Cell{Width: contentWidth, Height: r.height})
			var sb strings.Builder
			collectStructure(r.row.GetStructure(), &sb)
			rendered = append(rendered, renderedRow{
				rowIdx:    rowIdx,
				structure: strings.TrimSpace(sb.String()),
				fragments: rec.drawn,
			})
		}
	}

	wants := []struct {
		text  string
		prose bool
	}{
		{"First quoted paragraph.", true},
		{`fmt.Println("inside-quote")`, false},
		{"Second quoted paragraph.", true},
		{"Quoted item one", true},
		{"Quoted item two", true},
	}

	prevRow := -1
	pos := 0
	for _, w := range wants {
		found := -1
		for i := pos; i < len(rendered); i++ {
			if strings.Contains(rendered[i].structure, w.text) {
				found = i
				break
			}
		}
		if found < 0 {
			t.Fatalf("missing %q in order; got %q", w.text, joinRowValues(blocks))
		}
		rr := rendered[found]
		if rr.rowIdx <= prevRow {
			t.Fatalf("%q rendered on row %d, not strictly after previous row %d (text=%q)", w.text, rr.rowIdx, prevRow, rr.structure)
		}
		for _, other := range wants {
			if other.text != w.text && strings.Contains(rr.structure, other.text) {
				t.Fatalf("quote children ran together in one row: %q", rr.structure)
			}
		}
		if w.prose {
			checked := 0
			for _, frag := range rr.fragments {
				if frag.text == "•" {
					continue
				}
				checked++
				if frag.style != fontstyle.Italic {
					t.Fatalf("quoted prose %q fragment %q style = %v, want %v", w.text, frag.text, frag.style, fontstyle.Italic)
				}
				if frag.color != mutedColor {
					t.Fatalf("quoted prose %q fragment %q color = %v, want mutedColor", w.text, frag.text, frag.color)
				}
			}
			if checked == 0 {
				t.Fatalf("quoted prose %q rendered no text fragments", w.text)
			}
		}
		prevRow = rr.rowIdx
		pos = found + 1
	}
}

func TestMdToBlocks_DeeplyNestedQuotesStayWithinPageAndKeepMarkerClear(t *testing.T) {
	prefix := strings.Repeat("> ", 60)
	md := strings.Join([]string{
		prefix + "Deeply nested paragraph inside sixty quotes.",
		strings.TrimSpace(prefix),
		prefix + "- Deeply nested list item",
	}, "\n")

	blocks := mdToBlocks(testMeasurer(t), md)
	if len(blocks) == 0 {
		t.Fatal("want blocks from deeply nested quotes")
	}

	cfg := &entity.Config{MaxGridSize: gridSize}
	sawParagraph := false
	sawListRow := false
	rowIdx := 0
	for _, blk := range blocks {
		for _, r := range blk.rows {
			rowIdx++
			rec := &recordingProvider{rowIdx: rowIdx}
			r.row.SetConfig(cfg)
			r.row.Render(rec, entity.Cell{Width: contentWidth, Height: r.height})

			var markerEnd float64
			hasMarker := false
			firstItemStart := -1.0
			for _, frag := range rec.drawn {
				if frag.x < 0 || frag.x+frag.width > contentWidth+fragmentSlack+0.01 {
					t.Fatalf("fragment %q drawn outside page width [0, %.2f]: x=%.2f end=%.2f",
						frag.text, contentWidth, frag.x, frag.x+frag.width)
				}
				if strings.Contains(frag.text, "Deeply") && !hasMarker {
					sawParagraph = true
				}
				if frag.text == "•" {
					hasMarker = true
					markerEnd = frag.x + frag.width - fragmentSlack
				} else if hasMarker && firstItemStart < 0 {
					firstItemStart = frag.x
				}
			}
			if hasMarker {
				sawListRow = true
				if firstItemStart < 0 {
					t.Fatal("list row had marker without item text")
				}
				if markerEnd >= firstItemStart {
					t.Fatalf("list marker end %.2f overlaps item text start %.2f", markerEnd, firstItemStart)
				}
			}
		}
	}
	if !sawParagraph || !sawListRow {
		t.Fatalf("expected both paragraph (saw=%v) and list row (saw=%v) in deeply nested quote", sawParagraph, sawListRow)
	}
}

func TestMdToBlocks_GFMTableRendersAsTable(t *testing.T) {
	md := "| Area | Result |\n| --- | --- |\n| egress | pass |\n\n> quoted exotic"
	joined := joinRowValues(mdToBlocks(testMeasurer(t), md))
	for _, want := range []string{"Area", "Result", "egress", "pass", "quoted exotic"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("markdown table text %q: want substring %q", joined, want)
		}
	}
}

func TestMdToBlocks_EmptySafe(t *testing.T) {
	if blocks := mdToBlocks(testMeasurer(t), ""); len(blocks) != 0 {
		t.Fatalf("empty md: got %d blocks want 0", len(blocks))
	}
	if blocks := mdToBlocks(testMeasurer(t), "   \n\n"); len(blocks) != 0 {
		t.Fatalf("whitespace md: got %d blocks want 0", len(blocks))
	}
}

func TestRender_EmptySynthesisSafe(t *testing.T) {
	input := ReportInput{
		ReportHeader: ReportHeader{
			Title:       "Empty synth",
			RunID:       "run_empty",
			Project:     "acme/app",
			CompletedAt: "2026-07-08T15:04:05Z",
			HeadSHA:     "abc",
		},
		Synthesis: "",
	}
	pdf, err := Render(input)
	testutil.FailErr(t, "render empty synthesis", err)
	if len(pdf) < 100 {
		t.Fatalf("pdf too small: %d", len(pdf))
	}
	if !strings.HasPrefix(string(pdf), "%PDF") {
		t.Fatal("want PDF magic")
	}
}

func joinRowValues(blocks []block) string {
	var b strings.Builder
	for _, blk := range blocks {
		for _, r := range blk.rows {
			collectStructure(r.row.GetStructure(), &b)
		}
	}
	return b.String()
}

func collectStructure(n *node.Node[core.Structure], b *strings.Builder) {
	if n == nil {
		return
	}
	data := n.GetData()
	switch v := data.Value.(type) {
	case string:
		b.WriteString(v)
		b.WriteByte(' ')
	case fmt.Stringer:
		b.WriteString(v.String())
		b.WriteByte(' ')
	}
	for _, next := range n.GetNexts() {
		collectStructure(next, b)
	}
}
