package output

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/pkg/api"
)

type gosecJSONParser struct{}

func (gosecJSONParser) ID() string { return OutputParserGosecJSON }

type gosecIssue struct {
	Severity string `json:"severity"`
	RuleID   string `json:"rule_id"`
	Details  string `json:"details"`
	File     string `json:"file"`
	// Line is one line or a range such as 12-15.
	Line   string `json:"line"`
	Column string `json:"column"`
}

type gosecError struct {
	Line    int    `json:"line"`
	Column  int    `json:"column"`
	Message string `json:"error"`
}

// Parse reads gosec's report. Every error it lists is a gap, because gosec
// goes on without that part of the source.
func (gosecJSONParser) Parse(raw []byte) (*Result, error) {
	var report map[string]json.RawMessage
	if err := json.Unmarshal(raw, &report); err != nil {
		return nil, fmt.Errorf("gosec_json: invalid JSON (%d bytes): %w", len(raw), err)
	}
	var issues []gosecIssue
	var problems map[string][]gosecError
	for member, target := range map[string]any{"Issues": &issues, "Golang errors": &problems} {
		body, ok := report[member]
		if !ok || bytes.Equal(bytes.TrimSpace(body), []byte("null")) {
			return nil, fmt.Errorf("gosec_json: report has no %q", member)
		}
		if err := json.Unmarshal(body, target); err != nil {
			return nil, fmt.Errorf("gosec_json: %q: %w", member, err)
		}
	}
	result := &Result{
		Categories: []api.ScanCategory{api.ScanCategorySecurity},
		Findings:   make([]api.SecurityFinding, 0, len(issues)),
	}
	for _, issue := range issues {
		result.Findings = append(result.Findings, scanfindings.BuildSecurityFinding(scanfindings.FindingBuildOpts{
			DriverID:   "gosec",
			RuleID:     issue.RuleID,
			Level:      normalizeFindingsJSONLevel(issue.Severity),
			Message:    issue.Details,
			Kind:       api.FindingKindCustom,
			Locations:  []api.SecurityFindingLocation{issue.location()},
			Categories: result.Categories,
		}))
	}
	result.FindingsCount = len(result.Findings)
	for _, file := range slices.Sorted(maps.Keys(problems)) {
		for _, problem := range problems[file] {
			result.Warnings = append(result.Warnings, api.ScanWarning{
				Kind: api.ScanWarningTargetUnscanned, File: file, Message: strings.TrimSpace(problem.Message),
				StartLine: problem.Line, StartColumn: problem.Column,
			})
		}
	}
	return result, nil
}

func (i gosecIssue) location() api.SecurityFindingLocation {
	first, last, _ := strings.Cut(i.Line, "-")
	line := func(text string) int {
		number, err := strconv.Atoi(strings.TrimSpace(text))
		if err != nil || number < 0 {
			return 0
		}
		return number
	}
	return api.SecurityFindingLocation{
		URI: strings.TrimSpace(i.File), StartLine: line(first), EndLine: line(last), StartColumn: line(i.Column),
	}
}
