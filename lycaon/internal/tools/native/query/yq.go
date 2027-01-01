package query

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	nativejq "github.com/lycaon/lycaon/internal/tools/native/jq"
	"github.com/lycaon/lycaon/internal/tools/native/managedwrite"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/mikefarah/yq/v4/pkg/yqlib"
)

// yqlib keeps its preferences, expression parser and filename state in
// process globals, so evaluations run one at a time. Environment, file and
// system operators would reach the host process; they stay disabled.
var (
	yqEvaluation sync.Mutex
	yqSetup      sync.Once
)

func setupYq() {
	yqlib.InitExpressionParser()
	yqlib.ConfiguredSecurityPreferences = yqlib.SecurityPreferences{DisableEnvOps: true, DisableFileOps: true}
}

// yqRun is one mikefarah yq v4 invocation: `yq [eval|eval-all] [flags]
// [EXPRESSION] [FILE ...]`.
type yqRun struct {
	inv        *invocation
	all        bool
	expression string
	files      commandprogram.Fields
	input      string
	output     string
	// sources holds each file captured once, so -i reads and publishes
	// against the same revision.
	sources map[commandprogram.Field]*source
	results yqResults
}

// yqResults is what the program returned, apart from how it is printed.
type yqResults struct {
	count int
	// found reports a result other than null and false.
	found bool
}

func (r *yqResults) add(nodes *list.List) {
	for el := nodes.Front(); el != nil; el = el.Next() {
		r.count++
		node, ok := el.Value.(*yqlib.CandidateNode)
		r.found = r.found || ok && node.Tag != "!!null" && (node.Tag != "!!bool" || node.Value != "false")
	}
}

type resultPrinter struct {
	yqlib.Printer
	results *yqResults
}

func (p resultPrinter) PrintResults(nodes *list.List) error {
	p.results.add(nodes)
	return p.Printer.PrintResults(nodes)
}

// matched is -e: a program without a result other than null and false fails.
func (r *yqRun) matched() error {
	if r.inv.flag("-e") && !r.results.found {
		return errors.New("no matches found")
	}
	return nil
}

// runYq evaluates a yq expression with the yq v4 library. Errors print
// "Error: ..." and exit 1, as yq does; -i publishes the first file's result
// at its captured revisions.
func runYq(inv *invocation) error {
	if inv.managedWrite != nil {
		res, err := managedwrite.Execute(inv.ctx, managedwrite.ExecuteDeps{
			Revisions:    inv.owners.Revisions,
			Pins:         inv.owners.Pins,
			Write:        inv.owners.Write,
			Paths:        inv.paths,
			Memory:       inv.owners.Revisions.Memory,
			MaxFileBytes: inv.owners.limit("whole_file_bytes"),
			Program: managedwrite.ProgramLimits{
				Outputs: inv.owners.limit("query_outputs"),
				Elapsed: time.Duration(inv.owners.limit("query_elapsed_ms")) * time.Millisecond,
			},
			ExecutionID: inv.request.Invocation.Identity.ExecutionID,
		}, inv.tc, inv.managedWrite)
		inv.published = inv.published || res.Published
		var failed *nativejq.QueryError
		if errors.As(err, &failed) {
			_, _ = fmt.Fprintf(inv.stderr, "Error: %s\n", err)
			inv.status = 1
			return nil
		}
		return err
	}
	if inv.pythonYq() {
		return runPythonYq(inv)
	}
	yqSetup.Do(setupYq)
	run, err := newYqRun(inv)
	if err != nil {
		return err
	}
	if run == nil {
		return nil
	}
	yqEvaluation.Lock()
	defer yqEvaluation.Unlock()
	if inv.flag("-i") {
		return run.inPlace()
	}
	printer, err := run.printer(inv.out)
	if err != nil {
		return run.fail(err)
	}
	if err := run.evaluate(printer); err != nil {
		return run.fail(err)
	}
	if err := run.matched(); err != nil {
		return run.fail(err)
	}
	return nil
}

// newYqRun checks the operands against the options and resolves the formats.
func newYqRun(inv *invocation) (*yqRun, error) {
	run := &yqRun{inv: inv, sources: map[commandprogram.Field]*source{}, all: inv.operands.evaluateAll, files: inv.operands.files}
	if expression, ok := inv.value("--expression"); ok {
		run.expression = expression
	} else if inv.operands.query != nil {
		run.expression = inv.operands.query.Value
	}
	if inv.flag("-P") {
		if run.expression == "" {
			run.expression = yqlib.PrettyPrintExp
		} else {
			run.expression += " | " + yqlib.PrettyPrintExp
		}
	}
	switch {
	case inv.flag("-i") && (len(run.files) == 0 || run.files[0].Value == "-"):
		return nil, run.fail(errors.New("write in place flag only applicable when giving an expression and at least one file"))
	case inv.flag("-n") && len(run.files) > 0:
		return nil, run.fail(errors.New("cannot pass files in when using null-input flag"))
	case len(run.files) == 0 && !inv.flag("-n"):
		run.files = commandprogram.Fields{{Value: "-"}}
	}
	if err := run.formats(); err != nil {
		return nil, run.fail(err)
	}
	return run, nil
}

// formats resolves -p and -o: auto input follows the first file's
// extension (unknown is YAML) and auto output follows the input.
func (r *yqRun) formats() error {
	r.input = yqOption(r.inv, "-p", "auto")
	r.output = yqOption(r.inv, "-o", "auto")
	if r.inv.flag("-j") {
		_, _ = io.WriteString(r.inv.stderr, "Flag --tojson has been deprecated, please use -o=json instead\n")
		r.output = "json"
	}
	automatic := func(format string) bool { return format == "" || format == "auto" || format == "a" }
	first := ""
	if len(r.files) > 0 {
		first = r.files[0].Value
	}
	if automatic(r.input) {
		r.input = yqlib.FormatStringFromFilename(first)
		if _, err := yqlib.FormatFromString(r.input); err != nil {
			r.input = "yaml"
		}
		if automatic(r.output) {
			r.output = r.input
		}
	} else if automatic(r.output) {
		r.output = "yaml"
	}
	for _, format := range []string{r.input, r.output} {
		if _, err := yqlib.FormatFromString(format); err != nil {
			return err
		}
	}
	return nil
}

// yqOption is a value flag; yq's shorthand also accepts -o=json.
func yqOption(inv *invocation, key, fallback string) string {
	value, ok := inv.value(key)
	if !ok {
		return fallback
	}
	return strings.TrimPrefix(value, "=")
}

// yqImplicitFile decides whether the first positional operand is a file.
// Explicit path syntax is a file identity before path authority is checked;
// otherwise yq's existing regular-file rule distinguishes a bare filename
// from an expression. Null input takes the first operand as an expression.
func yqImplicitFile(ctx context.Context, paths *projectpaths.ProgramPaths, argv commandprogram.BoundArgv, field commandprogram.Field) (bool, error) {
	if _, nullInput := argv.Last("-n"); nullInput {
		return false, nil
	}
	operand := field.Value
	if projectpaths.MissingDatabaseNamespace(field) || projectpaths.DatabaseAddress(paths, operand) {
		return true, nil
	}
	if filepath.IsAbs(operand) || strings.HasPrefix(operand, "./") || strings.HasPrefix(operand, "../") || operand == "@scratch" || strings.HasPrefix(operand, "@scratch/") {
		return true, nil
	}
	stat, found, err := paths.LookupOperand(ctx, operand)
	if err != nil {
		if _, edit := argv.Last("-i"); edit {
			return false, err
		}
		// Read-only queries send outside paths to admission for review.
		reject := toolrejection.AsToolReject(err)
		return reject != nil && reject.Code == policycode.SurveyPathEscape, nil
	}
	return found && stat.Mode.IsRegular(), nil
}

// fail reports an ordinary yq error; typed refusals and interruption stop
// the run instead.
func (r *yqRun) fail(err error) error {
	if toolrejection.AsToolReject(err) != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, commandprogram.ErrConsumerClosed) {
		return err
	}
	_, _ = fmt.Fprintf(r.inv.stderr, "Error: %s\n", err)
	r.inv.status = 1
	return nil
}

// printer encodes results in the output format with yq's flags.
func (r *yqRun) printer(out io.Writer) (yqlib.Printer, error) {
	format, err := yqlib.FormatFromString(r.output)
	if err != nil {
		return nil, err
	}
	indent, err := r.indent()
	if err != nil {
		return nil, err
	}
	unwrap := format == yqlib.YamlFormat || format == yqlib.PropertiesFormat
	if value, ok := r.inv.argv.Last("-r"); ok {
		unwrap = len(value.Values) == 0 || strings.TrimPrefix(value.Values[0].Value, "=") != "false"
	}
	var encoder yqlib.Encoder
	switch format {
	case yqlib.YamlFormat:
		prefs := yqlib.ConfiguredYamlPreferences.Copy()
		prefs.Indent, prefs.UnwrapScalar, prefs.ColorsEnabled, prefs.PrintDocSeparators = indent, unwrap, false, !r.inv.flag("-N")
		encoder = yqlib.NewYamlEncoder(prefs)
	case yqlib.JSONFormat:
		encoder = yqlib.NewJSONEncoder(yqlib.JsonPreferences{Indent: indent, UnwrapScalar: unwrap})
	default:
		if format.EncoderFactory == nil {
			return nil, fmt.Errorf("no support for %s output format", r.output)
		}
		encoder = format.EncoderFactory()
	}
	if encoder == nil {
		return nil, fmt.Errorf("no support for %s output format", r.output)
	}
	printer := yqlib.NewPrinter(encoder, yqlib.NewSinglePrinterWriter(out))
	if r.inv.flag("-0") {
		printer.SetNulSepOutput(true)
	}
	return printer, nil
}

func (r *yqRun) decoder() (yqlib.Decoder, error) {
	format, err := yqlib.FormatFromString(r.input)
	if err != nil {
		return nil, err
	}
	if format == yqlib.YamlFormat {
		prefs := yqlib.ConfiguredYamlPreferences.Copy()
		prefs.EvaluateTogether = r.all
		return yqlib.NewYamlDecoder(prefs), nil
	}
	if format.DecoderFactory == nil {
		return nil, fmt.Errorf("no support for %s input format", r.input)
	}
	decoder := format.DecoderFactory()
	if decoder == nil {
		return nil, fmt.Errorf("no support for %s input format", r.input)
	}
	return decoder, nil
}

// evaluate runs the expression per document (eval) or once over every
// document (eval-all); with no documents it runs once over null.
func (r *yqRun) evaluate(printer yqlib.Printer) error {
	printer = resultPrinter{printer, &r.results}
	evaluator := yqlib.NewStreamEvaluator()
	if r.inv.flag("-n") {
		return evaluator.EvaluateNew(r.expression, printer)
	}
	decoder, err := r.decoder()
	if err != nil {
		return err
	}
	node, err := yqlib.ExpressionParser.ParseExpression(r.expression)
	if err != nil {
		return err
	}
	documents := list.New()
	var processed uint
	for index, file := range r.files {
		reader, label, err := r.reader(file)
		if err != nil {
			return err
		}
		if !r.all {
			count, err := evaluator.Evaluate(label, reader, node, printer, decoder)
			processed += count
			if err != nil {
				return err
			}
			continue
		}
		if err := readYqDocuments(documents, reader, label, index, decoder); err != nil {
			return err
		}
	}
	if !r.all {
		if processed == 0 {
			return evaluator.EvaluateNew(r.expression, printer)
		}
		return nil
	}
	if documents.Len() == 0 {
		return evaluator.EvaluateNew(r.expression, printer)
	}
	matches, err := yqlib.NewAllAtOnceEvaluator().EvaluateCandidateNodes(r.expression, documents)
	if err != nil {
		return err
	}
	return printer.PrintResults(matches)
}

// readYqDocuments decodes one file for eval-all, marking each document with
// its file as yq's own reader does.
func readYqDocuments(documents *list.List, reader io.Reader, label string, fileIndex int, decoder yqlib.Decoder) error {
	if err := decoder.Init(reader); err != nil {
		return err
	}
	for index := uint(0); ; index++ {
		node, err := decoder.Decode()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("bad file '%v': %w", label, err)
		}
		node.SetDocument(index)
		node.SetFilename(label)
		node.SetFileIndex(fileIndex)
		node.EvaluateTogether = true
		documents.PushBack(node)
	}
}

// capture pins a file once; an unreadable file is yq's open error.
func (r *yqRun) capture(file commandprogram.Field) (*source, error) {
	if captured, ok := r.sources[file]; ok {
		return captured, nil
	}
	captured, err := r.inv.captureSource(file)
	var failure *unreadable
	if errors.As(err, &failure) {
		return nil, fmt.Errorf("open %s: %s", file.Value, strings.ToLower(failure.reason))
	}
	if err != nil {
		return nil, err
	}
	r.sources[file] = captured
	return captured, nil
}
