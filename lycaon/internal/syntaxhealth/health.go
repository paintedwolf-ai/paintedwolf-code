// Package syntaxhealth classifies source syntax and parser failures.
package syntaxhealth

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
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
	// FaultLine is the line of the first part that the tree could not read, in
	// any language, or 0. It is set wherever Report is broken.
	FaultLine int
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

// Read parses src with its corrections and judges it, all in one budget. The
// caller releases the reading.
func Read(ctx context.Context, entry grammars.LangEntry, src []byte, purpose tsparse.Purpose) (read Reading) {
	read = Reading{Source: src, Report: Report{Language: entry.Name, Status: StatusUnsupported}}
	fail := func(err error) Reading {
		read.Release()
		var failure *tsparse.Failure
		if !errors.As(err, &failure) {
			failure = &tsparse.Failure{Reason: tsparse.ReasonPanic, Detail: err.Error(), Cause: err}
		}
		failure.Language, failure.SourceBytes = entry.Name, len(src)
		return Reading{Source: src, Report: failedReport(entry.Name, failure)}
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			read = fail(fmt.Errorf("parser panic: %v", recovered))
		}
	}()
	lang := entry.Language()
	ctx, stop, err := tsparse.WithBudget(ctx, lang, purpose)
	if err != nil {
		return fail(err)
	}
	defer stop()
	read.Tree, err = tsparse.Parse(ctx, lang, correctedText(ctx, entry.Name, src), purpose)
	if err != nil {
		return fail(err)
	}
	root := read.Tree.RootNode()
	faults := treeFaults(ctx, root, lang, src)
	read.FaultLine = faults.line
	if entry.Name == "json" && json.Valid(src) {
		read.Report = Report{Language: entry.Name, Status: StatusClean}
		read.FaultLine = 0
		return read
	}
	if supported(entry.Name) {
		faults.found = append(faults.found, structuralFaults(ctx, entry.Name, root, lang, src)...)
		read.Report = judge(entry.Name, src, lang, faults.found)
		// The report can name other lines: it is cut, and markup around a
		// stylesheet is no fault of the tree.
		var lines []int
		for _, item := range faults.found {
			lines = append(lines, int(item.from.Row)+1)
		}
		for _, diagnostic := range read.Report.Diagnostics {
			lines = append(lines, diagnostic.Row)
		}
		if len(lines) > 0 {
			read.FaultLine = min(cmp.Or(read.FaultLine, lines[0]), slices.Min(lines))
		}
	}
	if failure := tsparse.CancellationFailure(ctx, entry.Name, len(src)); failure != nil {
		return fail(failure)
	}
	return read
}

func judge(language string, src []byte, lang *gotreesitter.Language, faults []fault) Report {
	if language == "css" {
		if report, ok := cssLeadingMarkupReport(src); ok {
			return report
		}
	}
	report := Report{Language: language, Status: StatusClean}
	if len(faults) > 0 {
		report.Status = StatusBroken
		report.Burden = faultBurden(faults)
		report.Diagnostics, report.DiagnosticsTruncated = buildDiagnostics(faults, src, lang)
	}
	return report
}

// structuralFaults finds what is wrong in a tree that shows no error.
func structuralFaults(ctx context.Context, language string, root *gotreesitter.Node, lang *gotreesitter.Language, src []byte) []fault {
	switch language {
	case "python":
		return pythonStructuralFaults(ctx, root, lang, src)
	case "yaml":
		return yamlStructuralFaults(ctx, root, lang, src)
	case "css":
		return cssStructuralFaults(ctx, root, lang, src)
	default:
		return nil
	}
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
func correctedText(ctx context.Context, language string, src []byte) []byte {
	switch {
	case language == "css":
		return normalizeModernCSS(ctx, src)
	case language == "html":
		return correctedHTML(ctx, src)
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

// SameLanguage reports whether two files are read as one language, so that the
// faults of the one can be weighed against those of the other.
func SameLanguage(ctx context.Context, oldName string, old []byte, newName string, src []byte) bool {
	before, after := resolveEntry(ctx, "", oldName, old), resolveEntry(ctx, "", newName, src)
	return before != nil && after != nil && before.Name == after.Name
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
