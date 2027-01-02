package pongoplain

import (
	"fmt"
	"strings"
	"sync"

	"github.com/flosch/pongo2/v6"
)

// MissingValueHit records a {{ expr }} interpolation that evaluated to nil or
// an empty string while ObserveMissingValues was enabled on the recorder.
type MissingValueHit struct {
	Template string
	Line     int
	Col      int
	Expr     string
	Label    string
	Count    int
}

type colShift struct {
	rewrittenCol int
	delta        int
}

// rewrittenColShifts stores per-filename, per-line column shifts introduced by
// rewriteOutputs so siteFromToken reports original template columns.
var rewrittenColShifts sync.Map // map[string]map[int][]colShift

func originalCol(filename string, line, col int) int {
	raw, ok := rewrittenColShifts.Load(filename)
	if !ok {
		return col
	}
	shifts := raw.(map[int][]colShift)[line]
	if len(shifts) == 0 {
		return col
	}
	delta := 0
	for _, s := range shifts {
		if col > s.rewrittenCol {
			delta += s.delta
		} else {
			break
		}
	}
	return col - delta
}

// rewriteOutputs rewrites every {{ expr }} output interpolation outside
// comments, tags, and verbatim blocks into {% _v expr %} so tracked execution
// can observe missing or empty interpolations without changing rendered output.
// Line numbers stay identical; column shifts are recorded for originalCol.
func rewriteOutputs(filename, source string) string {
	if !strings.Contains(source, "{{") {
		return source
	}
	var out strings.Builder
	out.Grow(len(source) + 64)
	shifts := map[int][]colShift{}
	line := 1
	rewrittenCol := 1
	opaqueEnd := ""

	advance := func(s string) {
		out.WriteString(s)
		for i := 0; i < len(s); i++ {
			if s[i] == '\n' {
				line++
				rewrittenCol = 1
			} else {
				rewrittenCol++
			}
		}
	}

	i := 0
	for i < len(source) {
		if source[i] != '{' || i+1 >= len(source) {
			next := strings.IndexByte(source[i+1:], '{')
			if next < 0 {
				advance(source[i:])
				break
			}
			advance(source[i : i+1+next])
			i += 1 + next
			continue
		}
		switch source[i+1] {
		case '#':
			if opaqueEnd == "" {
				end := strings.Index(source[i+2:], "#}")
				if end < 0 {
					advance(source[i:])
					i = len(source)
					continue
				}
				advance(source[i : i+2+end+2])
				i += 2 + end + 2
				continue
			}
		case '%':
			end := strings.Index(source[i+2:], "%}")
			if end < 0 {
				advance(source[i:])
				i = len(source)
				continue
			}
			rawInner := source[i+2 : i+2+end]
			_, tag, _ := parseTagHeader(rawInner, i+2)
			if opaqueEnd != "" {
				if tag == opaqueEnd {
					opaqueEnd = ""
				}
			} else if tag == "verbatim" {
				opaqueEnd = "endverbatim"
			} else if tag == "comment" {
				opaqueEnd = "endcomment"
			}
			advance(source[i : i+2+end+2])
			i += 2 + end + 2
			continue
		case '{':
			if opaqueEnd == "" {
				end := findVariableClose(source, i+2)
				if end < 0 {
					advance(source[i:])
					i = len(source)
					continue
				}
				inner := source[i+2 : end]
				trimLeft := strings.HasPrefix(inner, "-")
				if trimLeft {
					inner = inner[1:]
				}
				trimRight := strings.HasSuffix(inner, "-")
				if trimRight {
					inner = inner[:len(inner)-1]
				}
				startCol := rewrittenCol
				if trimLeft {
					advance("{%- _v ")
				} else {
					advance("{% _v ")
				}
				// "{% _v " (6 bytes) replaces "{{" (2 bytes): +4 bytes to column position.
				shifts[line] = append(shifts[line], colShift{rewrittenCol: startCol, delta: 4})
				advance(inner)
				if trimRight {
					advance("-%}")
				} else {
					advance("%}")
				}
				i = end + 2
				continue
			}
		}
		advance(source[i : i+1])
		i++
	}
	if len(shifts) > 0 && filename != "" {
		rewrittenColShifts.Store(filename, shifts)
	}
	return out.String()
}

// findVariableClose finds the matching }} outside single/double quoted strings.
func findVariableClose(source string, start int) int {
	var quote byte
	for i := start; i+1 < len(source); i++ {
		c := source[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(source) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c == '}' && source[i+1] == '}' {
			return i
		}
	}
	return -1
}

type trackedValueNode struct {
	filename string
	line     int
	col      int
	rawExpr  string
	expr     pongo2.IEvaluator
}

func (node *trackedValueNode) Execute(ctx *pongo2.ExecutionContext, writer pongo2.TemplateWriter) *pongo2.Error {
	state, stateErr := requireExecState(ctx)
	if stateErr != nil {
		return stateErr
	}
	state.step()
	val, err := node.expr.Evaluate(ctx)
	if err != nil {
		return err
	}
	if rec := state.recorder(); rec != nil && rec.ObserveMissingValues && !isAtomReplay(ctx) {
		if val.IsNil() || val.String() == "" {
			rec.recordMissingValue(node.filename, node.line, node.col, node.rawExpr)
		}
	}
	if ctx.Autoescape && !val.IsNil() {
		var fErr *pongo2.Error
		val, fErr = pongo2.ApplyFilter("escape", val, nil)
		if fErr != nil {
			return fErr
		}
	}
	_, writeErr := writer.WriteString(val.String())
	if writeErr != nil {
		return ctx.OrigError(writeErr, nil)
	}
	return nil
}

func parseTrackedValueTag(_ *pongo2.Parser, start *pongo2.Token, arguments *pongo2.Parser) (pongo2.INodeTag, *pongo2.Error) {
	var rawParts []string
	// Snapshot the raw expression tokens for diagnostics before parsing.
	for i := 0; i < arguments.Count(); i++ {
		if tok := arguments.Get(i); tok != nil {
			rawParts = append(rawParts, tok.Val)
		}
	}
	expr, err := arguments.ParseExpression()
	if err != nil {
		return nil, err
	}
	if arguments.Remaining() > 0 {
		return nil, arguments.Error("Malformed variable output expression.", nil)
	}
	return &trackedValueNode{
		filename: start.Filename,
		line:     start.Line,
		col:      originalCol(start.Filename, start.Line, start.Col),
		rawExpr:  strings.Join(rawParts, ""),
		expr:     expr,
	}, nil
}

func (r *BranchRecorder) recordMissingValue(filename string, line, col int, expr string) {
	r.Mu.Lock()
	defer r.Mu.Unlock()
	if r.MissingValues == nil {
		r.MissingValues = make(map[string]*MissingValueHit)
	}
	resolved := filename
	if alias := r.Aliases[filename]; alias != "" {
		resolved = alias
	}
	key := fmt.Sprintf("%s@L%d:C%d:%s", resolved, line, col, expr)
	hit := r.MissingValues[key]
	if hit == nil {
		label := ""
		if r.Label != nil {
			label = r.Label()
		}
		hit = &MissingValueHit{
			Template: resolved,
			Line:     line,
			Col:      col,
			Expr:     expr,
			Label:    label,
		}
		r.MissingValues[key] = hit
	}
	hit.Count++
}
