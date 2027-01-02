package promptrender

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
)

var (
	recordsCall     = regexp.MustCompile(`sqlite3( -readonly)? (?:"[^"\n]*records\.db"|[^\s"]*records\.db)`)
	quotedSQL       = regexp.MustCompile(`^ "([^"]*)"`)
	singleQuotedSQL = regexp.MustCompile(`^ '([^']*)'`)
	heredocSQL      = regexp.MustCompile(`(?s)^ <<'?SQL'?\n(.*?)\nSQL`)
	insertChange    = regexp.MustCompile(`(?is)^\s*INSERT\s+INTO\s+(\w+)\s*\(([^)]*)\)\s*(VALUES|SELECT)\b`)
	updateChange    = regexp.MustCompile(`(?is)^\s*UPDATE\s+(\w+)\s+SET\s+(.*?)(?:\s+WHERE\s|$)`)
	deleteChange    = regexp.MustCompile(`(?is)^\s*DELETE\s+FROM\s+(\w+)\b`)
	sqlText         = regexp.MustCompile(`'(?:[^']|'')*'`)
	assignedName    = regexp.MustCompile(`(\w+)\s*=`)
	placeholder     = regexp.MustCompile(`<[^<>\n]+>`)
	recordChanges   atomic.Int64
)

// offeredStatementViolations holds every statement on the session records that a
// text offers its reader to the host's own admission check: it compiles and is
// admitted by shell.CheckCanRun under the reader's reach and write permissions.
func offeredStatementViolations(text string, reader prompts.Reader) []toolvocabtest.SubjectViolation {
	var out []toolvocabtest.SubjectViolation
	for _, match := range recordsCall.FindAllStringSubmatchIndex(text, -1) {
		readOnly := match[2] >= 0
		rest := text[match[1]:]
		report := func(claim, reason string) {
			out = append(out, toolvocabtest.SubjectViolation{
				Claim: claim, Reason: reason, Line: 1 + strings.Count(text[:match[0]], "\n"),
			})
		}
		statement := quotedSQL.FindStringSubmatch(rest)
		if statement == nil {
			statement = singleQuotedSQL.FindStringSubmatch(rest)
		}
		if statement == nil {
			statement = heredocSQL.FindStringSubmatch(rest)
		}
		if statement == nil {
			report(text[match[0]:match[1]], "offers the session records without a statement that can be read")
			continue
		}
		if strings.HasPrefix(statement[1], ".") {
			continue
		}
		if err := admitRecordStatement(statement[1], readOnly, reader); err != nil {
			report(statement[1], "not admitted: "+err.Error())
			continue
		}
		change, ok := readRecordChange(statement[1])
		if !ok {
			continue
		}
		recordChanges.Add(1)
		if !reader.CanWriteRecordRelation(change.relation, change.form, change.columns...) {
			report(statement[1], "its reader may not make this change")
		}
	}
	return out
}

type recordChange struct {
	relation recordrelations.Name
	form     recordrelations.WriteFormKind
	columns  []string
}

// readRecordChange reads the table, form and columns of a statement that
// compiled. It is false for one that only reads.
func readRecordChange(statement string) (recordChange, bool) {
	if m := insertChange.FindStringSubmatch(statement); m != nil {
		form := recordrelations.WriteFormInsert
		if strings.EqualFold(m[3], "SELECT") {
			form = recordrelations.WriteFormInsertSelect
		}
		var columns []string
		for name := range strings.SplitSeq(m[2], ",") {
			columns = append(columns, strings.TrimSpace(name))
		}
		return recordChange{recordrelations.Name(m[1]), form, columns}, true
	}
	if m := updateChange.FindStringSubmatch(statement); m != nil {
		var columns []string
		for _, name := range assignedName.FindAllStringSubmatch(sqlText.ReplaceAllString(m[2], "''"), -1) {
			columns = append(columns, name[1])
		}
		return recordChange{recordrelations.Name(m[1]), recordrelations.WriteFormUpdate, columns}, true
	}
	if m := deleteChange.FindStringSubmatch(statement); m != nil {
		return recordChange{recordrelations.Name(m[1]), recordrelations.WriteFormDelete, nil}, true
	}
	return recordChange{}, false
}

var admittedStatements sync.Map

// admitRecordStatement checks statement through shell.CheckCanRun — the same
// SQLite compilation, hardening authorizer, and record-admission check that a
// chat's statement meets. A <word> outside a text stands for the number that
// the reader puts there.
func admitRecordStatement(statement string, readOnly bool, reader prompts.Reader) error {
	var bound strings.Builder
	last := 0
	for _, at := range sqlText.FindAllStringIndex(statement, -1) {
		bound.WriteString(placeholder.ReplaceAllString(statement[last:at[0]], "1"))
		bound.WriteString(statement[at[0]:at[1]])
		last = at[1]
	}
	bound.WriteString(placeholder.ReplaceAllString(statement[last:], "1"))
	words := []string{"sqlite3"}
	if readOnly {
		words = append(words, "-readonly")
	}
	words = append(words, recordrelations.RecordsName, bound.String())
	reach, mode, serves := reader.RecordAdmission()
	var writable []string
	if !readOnly && serves != nil {
		for _, rel := range recordrelations.All() {
			if reach.MayWrite(rel, mode, serves) {
				writable = append(writable, string(rel.Name))
			}
		}
	}
	key := fmt.Sprintf("%t|%s|%s|%v|%q", readOnly, mode, bound.String(), reach.ForPreparing(), writable)
	if seen, ok := admittedStatements.Load(key); ok {
		err, _ := seen.(error)
		return err
	}
	err := shell.CheckCanRun(context.Background(), words, reach, shell.TurnWrites{Mode: mode, Serves: serves})
	admittedStatements.Store(key, err)
	return err
}
