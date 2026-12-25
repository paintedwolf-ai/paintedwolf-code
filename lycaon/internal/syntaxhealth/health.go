// Package syntaxhealth classifies source syntax and parser failures.
package syntaxhealth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// Status distinguishes valid syntax from incomplete or failed analysis.
type Status string

const (
	StatusUnsupported Status = "unsupported"
	StatusOverridden  Status = "overridden"
	StatusClean       Status = "clean"
	StatusBroken      Status = "broken"
	StatusIncomplete  Status = "incomplete"
	StatusFailed      Status = "failed"
)

const (
	maxDiagnostics      = 20
	maxCollectedFaults  = 512
	syntaxSnippetMaxLen = 80
)

const (
	DiagnosticError   = "error"
	DiagnosticMissing = "missing"
)

// Diagnostic locates a recovered or missing syntax node.
type Diagnostic struct {
	Row       int    `json:"row"`
	Col       int    `json:"col"`
	EndRow    int    `json:"end_row"`
	EndCol    int    `json:"end_col"`
	StartByte int    `json:"start_byte"`
	EndByte   int    `json:"end_byte"`
	Snippet   string `json:"snippet"`
	Kind      string `json:"kind"`
	NodeType  string `json:"node_type,omitempty"`
}

// Burden is a monotonic syntax-repair score. SpanBytes measures the union of
// leaf recovery spans; Faults breaks ties and counts zero-width missing nodes.
type Burden struct {
	SpanBytes int `json:"span_bytes"`
	Faults    int `json:"faults"`
}

// Report is the complete parser-health result for one source snapshot.
type Report struct {
	Language             string           `json:"language,omitempty"`
	Status               Status           `json:"status"`
	Diagnostics          []Diagnostic     `json:"diagnostics,omitempty"`
	DiagnosticsTruncated bool             `json:"diagnostics_truncated,omitempty"`
	Burden               Burden           `json:"burden"`
	Failure              *tsparse.Failure `json:"failure,omitempty"`
}

// Reading is a source text parsed once and judged.
type Reading struct {
	// Tree is that of the corrected text: a grammar can be behind its language,
	// and then valid text is rewritten in place before it is parsed. At most a
	// last line end is added. Tree is nil where Report has a Failure.
	Tree *gotreesitter.Tree
	// Source is the text as it was given.
	Source []byte
	// Report says nothing of the syntax of a language without support.
	Report Report
}

// Release ends the use of the tree.
func (r Reading) Release() {
	if r.Tree != nil {
		r.Tree.Release()
	}
}

// Analyze classifies one complete source snapshot under the selected host budget.
func Analyze(ctx context.Context, langName, filename string, src []byte, purpose tsparse.Purpose) Report {
	if failure := tsparse.CancellationFailure(ctx, langName, len(src)); failure != nil {
		return failedReport(failure.Language, failure)
	}
	entry := resolveEntry(ctx, langName, filename, src)
	if entry == nil || entry.Language == nil || !supported(entry.Name) {
		return Report{Status: StatusUnsupported}
	}
	read := Read(ctx, *entry, src, purpose)
	defer read.Release()
	return read.Report
}

// Read parses src with its corrections and judges it. The caller releases the
// reading.
func Read(ctx context.Context, entry grammars.LangEntry, src []byte, purpose tsparse.Purpose) (read Reading) {
	read = Reading{Source: src, Report: Report{Language: entry.Name, Status: StatusUnsupported}}
	fail := func(err error) Reading {
		read.Release()
		var failure *tsparse.Failure
		if !errors.As(err, &failure) {
			failure = &tsparse.Failure{Reason: tsparse.ReasonPanic, Language: entry.Name, SourceBytes: len(src), Detail: err.Error(), Cause: err}
		}
		return Reading{Source: src, Report: failedReport(entry.Name, failure)}
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			read = fail(fmt.Errorf("parser panic: %v", recovered))
		}
	}()
	if failure := tsparse.CancellationFailure(ctx, entry.Name, len(src)); failure != nil {
		return fail(failure)
	}
	lang := entry.Language()
	tree, err := tsparse.Parse(ctx, lang, correctedText(entry.Name, src), purpose)
	if err != nil {
		return fail(err)
	}
	read.Tree = tree
	if !supported(entry.Name) {
		return read
	}
	faults := collectLeafFaults(tree.RootNode(), lang, src)
	if entry.Name == "html" && len(faults) > 0 {
		if repaired := normalizeHTMLTextFaults(src, faults, lang); repaired != nil {
			tree, err = tsparse.Parse(ctx, lang, repaired, purpose)
			if err != nil {
				return fail(err)
			}
			read.Tree.Release()
			read.Tree = tree
			faults = collectLeafFaults(tree.RootNode(), lang, src)
		}
	}
	switch entry.Name {
	case "python":
		faults = append(faults, pythonStructuralFaults(tree.RootNode(), lang, src)...)
	case "yaml":
		faults = append(faults, yamlStructuralFaults(tree.RootNode(), lang, src)...)
	case "css":
		if report, ok := cssLeadingMarkupReport(src); ok {
			read.Report = report
			return read
		}
		faults = append(faults, cssStructuralFaults(tree.RootNode(), lang, src)...)
	}
	read.Report.Status = StatusClean
	if len(faults) > 0 {
		read.Report.Status = StatusBroken
		read.Report.Burden = faultBurden(faults)
		read.Report.Diagnostics, read.Report.DiagnosticsTruncated = buildDiagnostics(faults, src, lang)
	}
	return read
}

func failedReport(language string, failure *tsparse.Failure) Report {
	status := StatusFailed
	if failure.Incomplete() {
		status = StatusIncomplete
	}
	return Report{Language: language, Status: status, Failure: failure}
}

// correctedText rewrites valid text that the grammar does not know. Every place
// in the result is the same place in src.
func correctedText(language string, src []byte) []byte {
	switch {
	case language == "css":
		return normalizeModernCSS(src)
	case language == "dockerfile" && len(src) > 0 && src[len(src)-1] != '\n':
		return append(bytes.Clone(src), '\n')
	default:
		return src
	}
}

func resolveEntry(ctx context.Context, langName, filename string, src []byte) *grammars.LangEntry {
	if name := strings.TrimSpace(langName); name != "" {
		return grammars.DetectLanguageByName(name)
	}
	return filekind.Detect(ctx, filekind.DetectReq{
		Filename:   filename,
		HeadSample: src,
		Mode:       filekind.DepthShallow,
	}).Grammar
}

func supported(name string) bool {
	if name == "css" {
		return true
	}
	for _, candidate := range filekind.SupportedLanguages() {
		if candidate == name {
			return true
		}
	}
	return false
}

type fault struct {
	node  *gotreesitter.Node
	start int
	end   int
	kind  string
}

// OnlyLineEnd reports a missing part that is just the line end behind the last
// line, which some grammars ask for and no language does.
func OnlyLineEnd(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) bool {
	return node.IsMissing() && node.Type(lang) == "\n" && len(bytes.TrimSpace(src[min(int(node.StartByte()), len(src)):])) == 0
}

func collectLeafFaults(root *gotreesitter.Node, lang *gotreesitter.Language, src []byte) []fault {
	var out []fault
	var walk func(*gotreesitter.Node) bool
	walk = func(node *gotreesitter.Node) bool {
		if node == nil || len(out) >= maxCollectedFaults {
			return false
		}
		childFault := false
		for i := 0; i < node.ChildCount(); i++ {
			if walk(node.Child(i)) {
				childFault = true
			}
		}
		isFault := (node.IsError() || node.IsMissing()) && !OnlyLineEnd(node, lang, src)
		if isFault && !childFault {
			kind := DiagnosticError
			if node.IsMissing() {
				kind = DiagnosticMissing
			}
			out = append(out, fault{
				node: node, start: int(node.StartByte()), end: int(node.EndByte()), kind: kind,
			})
		}
		return isFault || childFault
	}
	walk(root)
	return out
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
		start, end := item.node.StartPoint(), item.node.EndPoint()
		row := int(start.Row) + 1
		var snippet string
		if row >= 1 && row <= len(lines) {
			snippet = runeclamp.ClampBytes(strings.TrimSpace(lines[row-1]), syntaxSnippetMaxLen)
		}
		all = append(all, Diagnostic{
			Row: row, Col: int(start.Column) + 1,
			EndRow: int(end.Row) + 1, EndCol: int(end.Column) + 1,
			StartByte: item.start, EndByte: item.end,
			Snippet: snippet, Kind: item.kind, NodeType: item.node.Type(language),
		})
	}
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
	truncated := len(all) > maxDiagnostics || len(faults) >= maxCollectedFaults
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
