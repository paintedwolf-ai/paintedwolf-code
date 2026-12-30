// Package syntaxhealth classifies source syntax and parser failures.
package syntaxhealth

import (
	"bytes"
	"context"
	"encoding/json"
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

// Analyze classifies one complete source snapshot under the selected host budget.
func Analyze(ctx context.Context, langName, filename string, src []byte, purpose tsparse.Purpose) Report {
	return AnalyzeWithTree(ctx, langName, filename, src, purpose, nil)
}

// AnalyzeWithTree classifies one complete source snapshot, reusing reusedTree
// when its language and effective parse bytes match without releasing it.
func AnalyzeWithTree(ctx context.Context, langName, filename string, src []byte, purpose tsparse.Purpose, reusedTree *gotreesitter.Tree) (report Report) {
	if failure := tsparse.CancellationFailure(ctx, langName, len(src)); failure != nil {
		return Report{Language: failure.Language, Status: StatusIncomplete, Failure: failure}
	}
	entry := resolveEntry(ctx, langName, filename, src)
	if entry == nil || entry.Language == nil || !supported(entry.Name) {
		return Report{Status: StatusUnsupported}
	}
	if entry.Name == "css" {
		if report, ok := cssLeadingMarkupReport(src); ok {
			return report
		}
	}
	if entry.Name == "json" && json.Valid(src) {
		return Report{Language: entry.Name, Status: StatusClean}
	}
	report.Language = entry.Name
	defer func() {
		if recovered := recover(); recovered != nil {
			cause := fmt.Errorf("parser panic: %v", recovered)
			report = Report{
				Language: entry.Name,
				Status:   StatusFailed,
				Failure:  &tsparse.Failure{Reason: "panic", Language: entry.Name, SourceBytes: len(src), Detail: cause.Error(), Cause: cause},
			}
		}
	}()
	parseSrc := src
	if entry.Name == "css" {
		parseSrc = normalizeModernCSS(src)
	}
	if entry.Name == "dockerfile" && len(src) > 0 && src[len(src)-1] != '\n' {
		// The grammar requires a line terminator; source bytes remain unchanged.
		parseSrc = append(append([]byte(nil), src...), '\n')
	}
	lang := entry.Language()
	var tree *gotreesitter.Tree
	if canReuseTree(reusedTree, lang, parseSrc) {
		tree = reusedTree
	} else {
		parsed, err := tsparse.Parse(ctx, lang, parseSrc, purpose)
		if err != nil {
			report.Status = StatusFailed
			if errors.As(err, &report.Failure) && report.Failure.Incomplete() {
				report.Status = StatusIncomplete
			}
			return report
		}
		defer parsed.Release()
		tree = parsed
	}
	faults := collectLeafFaults(tree.RootNode())
	if report.Language == "html" && len(faults) > 0 {
		if repaired := normalizeHTMLTextFaults(src, faults, lang); repaired != nil {
			normalized, err := tsparse.Parse(ctx, lang, repaired, purpose)
			if err != nil {
				report.Status = StatusFailed
				if errors.As(err, &report.Failure) && report.Failure.Incomplete() {
					report.Status = StatusIncomplete
				}
				return report
			}
			defer normalized.Release()
			faults = collectLeafFaults(normalized.RootNode())
		}
	}
	if report.Language == "python" {
		faults = append(faults, pythonStructuralFaults(tree.RootNode(), lang, src)...)
	}
	if report.Language == "css" {
		faults = append(faults, cssStructuralFaults(tree.RootNode(), lang, src)...)
	}
	if len(faults) == 0 {
		report.Status = StatusClean
		return report
	}
	report.Status = StatusBroken
	report.Burden = faultBurden(faults)
	report.Diagnostics, report.DiagnosticsTruncated = buildDiagnostics(faults, src, lang)
	return report
}

func canReuseTree(reused *gotreesitter.Tree, lang *gotreesitter.Language, parseSrc []byte) bool {
	if reused == nil || reused.Language() != lang {
		return false
	}
	reusedSrc := reused.Source()
	if len(reusedSrc) != len(parseSrc) {
		return false
	}
	if len(parseSrc) == 0 {
		return true
	}
	if &reusedSrc[0] == &parseSrc[0] {
		return true
	}
	return bytes.Equal(reusedSrc, parseSrc)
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

func collectLeafFaults(root *gotreesitter.Node) []fault {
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
		isFault := node.IsError() || node.IsMissing()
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
