package query

import (
	"container/list"
	"errors"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/docedit"
	nativejq "github.com/lycaon/lycaon/internal/tools/native/jq"
	"github.com/lycaon/lycaon/internal/tools/safecmd"
	"github.com/mikefarah/yq/v4/pkg/yqlib"
)

// inPlace evaluates into the first file and publishes the result at the
// revisions it read; unchanged text publishes nothing.
func (r *yqRun) inPlace() error {
	target := r.files[0]
	bound, err := r.inv.paths.Bind(r.inv.ctx, target.Value, true)
	if err != nil {
		return err
	}
	if bound.Null {
		return r.inv.usage(target.Value, "a document PATH for -i")
	}
	source, err := r.capture(target)
	if err != nil {
		return r.fail(err)
	}
	destination, err := r.inv.owners.Revisions.CaptureDestination(r.inv.ctx, r.inv.tc, bound.Resolved.Abs)
	if err != nil {
		return err
	}
	if err := r.inv.recordPin(destination); err != nil {
		return err
	}
	displayPath := bound.Resolved.DisplayPath
	if displayPath == "" {
		displayPath = target.Value
	}
	edited, err := r.edited(displayPath, source)
	if err != nil {
		return r.fail(err)
	}
	if edited == source.text {
		return nil
	}
	return r.inv.publishEdited(source, destination, edited)
}

func (inv *invocation) publishEdited(source *source, destination toolcontract.ExecutionRevision, edited string) error {
	work := &queryWorking{inv: inv}
	defer work.Close()
	if err := work.resize(int64(len(edited))); err != nil {
		return err
	}
	return inv.publishText(source, destination, edited, work)
}

// edited is the first file's new text. A conversion to another format, or a
// request for another layout, prints the whole document; anything else changes
// the text where the result differs.
func (r *yqRun) edited(displayPath string, src *source) (string, error) {
	in, err := yqlib.FormatFromString(r.input)
	if err != nil {
		return "", err
	}
	out, err := yqlib.FormatFromString(r.output)
	if err != nil {
		return "", err
	}
	if in != out {
		return r.printedResults(displayPath)
	}
	switch in {
	case yqlib.JSONFormat, yqlib.YamlFormat, yqlib.TomlFormat:
		return r.editStructured(displayPath, in.FormalName, src)
	}
	if r.inv.flag("-0") || r.reformats() {
		return r.printedResults(displayPath)
	}
	return r.editPrinted(displayPath, src)
}

func (r *yqRun) reformats() bool {
	return r.inv.flag("-P") || r.inv.flag("-I") || r.inv.flag("-N")
}

func (r *yqRun) editStructured(displayPath, format string, src *source) (string, error) {
	if r.inv.flag("-0") {
		return "", r.inv.usage("-0", "no NUL separator for same-format in-place structured edit")
	}
	doc, err := r.inv.openDocument(displayPath, format, src.text)
	if err != nil {
		return "", err
	}
	if doc.Format() != "json" && r.reformats() {
		if err := doc.Reprintable(); err != nil {
			return "", err
		}
		return r.printedResults(displayPath)
	}
	unit, reindent, err := r.jsonIndent()
	if err != nil {
		return "", err
	}
	was, results, err := r.editResults(doc, src)
	if err == nil {
		err = r.writable(displayPath)
	}
	if err != nil {
		return "", err
	}
	text, err := doc.Edit(r.expression, was, results, doc.CandidateValues)
	if err != nil || !reindent {
		return text, err
	}
	text, err = docedit.ReindentJSON(text, unit, r.inv.owners.limit("whole_file_bytes"))
	var over *docedit.ErrLimit
	if errors.As(err, &over) {
		return "", tools.CommandLimitExceeded("whole_file_bytes", over.Limit, over.Observed)
	}
	return text, err
}

// jsonIndent is the layout -I or -P asks of a JSON document.
func (r *yqRun) jsonIndent() (unit string, asked bool, err error) {
	if _, ok := r.inv.value("-I"); !ok {
		return "  ", r.inv.flag("-P"), nil
	}
	indent, err := r.indent()
	if err != nil {
		return "", false, err
	}
	return strings.Repeat(" ", indent), true, nil
}

// indent is -I's width.
func (r *yqRun) indent() (int, error) {
	text, ok := r.inv.value("-I")
	if !ok {
		return 2, nil
	}
	indent, err := strconv.Atoi(strings.TrimPrefix(text, "="))
	if err != nil || indent < 0 {
		return 0, errors.New("indent must not be negative")
	}
	if maxBytes := r.inv.owners.limit("whole_file_bytes"); maxBytes > 0 && int64(indent) > maxBytes {
		return 0, tools.CommandLimitExceeded("whole_file_bytes", maxBytes, int64(indent))
	}
	return indent, nil
}

// editResults evaluates the expression over every file and keeps, for each
// result, the document of the first file it continues.
func (r *yqRun) editResults(doc *nativejq.Document, src *source) ([]*docedit.Value, []docedit.Result, error) {
	nodes, was, err := doc.Candidates(src.text)
	if err != nil {
		return nil, nil, err
	}
	together := list.New()
	var results []docedit.Result
	evaluate := func(documents *list.List, input func(*yqlib.CandidateNode) int) error {
		expression := r.expression
		if expression == "" {
			expression = "."
		}
		matches, err := yqlib.NewAllAtOnceEvaluator().EvaluateCandidateNodes(expression, documents)
		if err != nil {
			return err
		}
		r.results.add(matches)
		for el := matches.Front(); el != nil; el = el.Next() {
			node, ok := el.Value.(*yqlib.CandidateNode)
			if !ok || node == nil {
				continue
			}
			value, err := doc.ResultValue(node)
			if err != nil {
				return doc.Reject(err)
			}
			results = append(results, docedit.Result{Value: value, Input: input(node)})
		}
		return nil
	}
	for index, file := range r.files {
		if index > 0 {
			if nodes, err = r.otherDocuments(file); err != nil {
				return nil, nil, err
			}
		}
		for i, node := range nodes {
			node.SetFilename(file.Value)
			node.SetFileIndex(index)
			if r.all {
				node.EvaluateTogether = true
				together.PushBack(node)
				continue
			}
			alone := list.New()
			alone.PushBack(node)
			input := i
			if index > 0 {
				input = -1
			}
			if err := evaluate(alone, func(*yqlib.CandidateNode) int { return input }); err != nil {
				return nil, nil, err
			}
		}
	}
	if !r.all {
		return was, results, nil
	}
	err = evaluate(together, func(node *yqlib.CandidateNode) int {
		if node.GetFileIndex() != 0 || int(node.GetDocument()) >= len(was) {
			return -1
		}
		return int(node.GetDocument())
	})
	return was, results, err
}

// otherDocuments reads a further file, whose values have no place in the
// edited text.
func (r *yqRun) otherDocuments(file commandprogram.Field) ([]*yqlib.CandidateNode, error) {
	src, err := r.capture(file)
	if err != nil {
		return nil, err
	}
	doc, err := r.inv.openDocument(file.Value, r.input, src.text)
	if err != nil {
		return nil, err
	}
	return doc.ForeignCandidates(src.text)
}

// editPrinted edits a format that only a printer can write. What the program
// changed in the printed document is changed at the same place of the text.
func (r *yqRun) editPrinted(displayPath string, src *source) (string, error) {
	reprint := func(text string) (string, error) {
		return r.printed(func(printer yqlib.Printer) error {
			decoder, err := r.decoder()
			if err != nil {
				return err
			}
			identity, err := yqlib.ExpressionParser.ParseExpression(".")
			if err != nil {
				return err
			}
			evaluator := yqlib.NewStreamEvaluator()
			count, err := evaluator.Evaluate(displayPath, strings.NewReader(text), identity, printer, decoder)
			if err == nil && count == 0 {
				err = evaluator.EvaluateNew(".", printer)
			}
			return err
		})
	}
	after, err := r.printedResults(displayPath)
	if err != nil {
		return "", err
	}
	before, err := reprint(src.text)
	if err != nil {
		return "", err
	}
	edited, ok := docedit.Printed(src.text, before, after)
	if ok {
		again, err := reprint(edited)
		ok = err == nil && docedit.SamePrint(again, after)
	}
	if !ok {
		return "", safecmd.Reject(policycode.JqEditLossy, map[string]any{"path": displayPath, "format": r.input, "kind": "layout"})
	}
	return edited, nil
}

// writable decides whether the program's results may replace the file, from
// the results alone and not from how they are printed.
func (r *yqRun) writable(displayPath string) error {
	if err := r.matched(); err != nil {
		return err
	}
	if r.results.count == 0 {
		return safecmd.Reject(policycode.JqEditEmpty, map[string]any{"path": displayPath, "query": r.expression})
	}
	return nil
}

// printedResults is the program's results in yq's own print.
func (r *yqRun) printedResults(displayPath string) (string, error) {
	text, err := r.printed(r.evaluate)
	if err != nil {
		return "", err
	}
	if err := r.writable(displayPath); err != nil {
		return "", err
	}
	out, err := yqlib.FormatFromString(r.output)
	if err != nil {
		return "", err
	}
	switch out {
	case yqlib.JSONFormat, yqlib.YamlFormat, yqlib.TomlFormat:
		return r.inv.respelled(displayPath, out.FormalName, text)
	}
	return text, nil
}

// printed holds one evaluation's output with yq's own printer.
func (r *yqRun) printed(evaluate func(yqlib.Printer) error) (string, error) {
	result, err := r.inv.owners.Revisions.NewBufferedBytes(r.inv.ctx, r.inv.owners.limit("whole_file_bytes"), "whole_file_bytes")
	if err != nil {
		return "", err
	}
	defer result.Close()
	printer, err := r.printer(result)
	if err != nil {
		return "", err
	}
	if err := evaluate(printer); err != nil {
		return "", err
	}
	return string(result.Bytes), nil
}
