package sqlschema

import (
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const queriesDir = "lycaon/internal/db/queries"

// Keep quoted identifiers and strings atomic. Only real line comments
// introduce sqlc statements.
var sqlToken = regexp.MustCompile("(?s)--[^\\n]*|/\\*.*?\\*/|'(?:''|[^'])*'|\"(?:\"\"|[^\"])*\"|`[^`]*`|\\[[^\\]]*\\]|[a-zA-Z_0-9$]+|\\S")

type sqlPart struct {
	word string
	body sqlParts
}

type sqlParts []sqlPart

func (p sqlParts) word(i int) string {
	if i < 0 || i >= len(p) {
		return ""
	}
	return p[i].word
}

func (p sqlParts) key() string {
	words := make([]string, len(p))
	for i, item := range p {
		words[i] = item.word
		switch item.word {
		case "(":
			words[i] += item.body.key() + ")"
		case "case":
			words[i] += " " + item.body.key() + " end"
		}
	}
	return strings.Join(words, " ")
}

func sqlGroup(tokens *[]string, end string) sqlParts {
	var out sqlParts
	for len(*tokens) > 0 {
		word := (*tokens)[0]
		*tokens = (*tokens)[1:]
		if !strings.HasPrefix(word, "'") {
			word = strings.ToLower(word)
		}
		if word == end {
			break
		}
		part := sqlPart{word: word}
		switch word {
		case "(":
			part.body = sqlGroup(tokens, ")")
		case "case":
			part.body = sqlGroup(tokens, "end")
		}
		out = append(out, part)
	}
	return out
}

func sqlQueriesGuardJSONExtractWithJSONValid(r *invariants.Run) {
	checked := 0
	for _, tf := range r.Tree(queriesDir, ".sql") {
		name := ""
		source := r.Text(path.Join(queriesDir, tf.Rel))
		file := r.Go().Fset.AddFile(filepath.Join(r.Go().ModuleDir, "internal/db/queries", tf.Rel), -1, len(source))
		file.SetLinesForContent([]byte(source))
		start := 0
		var tokens []string
		check := func() {
			stmt := sqlGroup(&tokens, "")
			seen := map[string]int{}
			stmt.extractions(stmt.boundColumns(), nil, nil, func(args string, guarded bool) {
				checked++
				if guarded {
					return
				}
				seen[args]++
				key := fmt.Sprintf("%s:%s:%s:%d", path.Base(tf.Rel), name, args, seen[args])
				if !r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: key}) {
					r.ReportAt(file.Pos(start), invariants.ID{Call: "check", Finding: "violation", Key: key}, "%s: protect this extraction in the THEN arm of CASE WHEN json_valid on its stored input", key)
				}
			})
		}
		for _, loc := range sqlToken.FindAllStringIndex(source, -1) {
			t := source[loc[0]:loc[1]]
			switch {
			case strings.HasPrefix(t, "--"):
				if fields := strings.Fields(t[2:]); len(fields) >= 2 && fields[0] == "name:" {
					check()
					name, start = fields[1], loc[0]
				}
			case !strings.HasPrefix(t, "/*"):
				tokens = append(tokens, t)
			}
		}
		check()
	}
	r.Expect(checked, "json_extract calls on stored SQL columns")
}

func (p sqlParts) bound() bool {
	if len(p) == 2 && p.word(0) == "cast" && p.word(1) == "(" {
		args := p[1].body
		return args.word(4) == "as" && args.word(5) == "text" && len(args) == 6 && args[:4].bound()
	}
	return len(p) == 4 && p.word(0) == "sqlc" && p.word(1) == "." && p.word(2) == "arg" && p.word(3) == "("
}

// A name is bound only for a reference to that CTE, in a SELECT where
// the CTE is the sole source. Do not assume all columns named filters are safe.
func (p sqlParts) boundColumns() map[string][]string {
	out := map[string][]string{}
	if p.word(0) != "with" {
		return out
	}
	for i := 1; p.word(i+1) == "as" && p.word(i+2) == "("; i += 4 {
		body := p[i+2].body
		if body.word(0) != "select" {
			continue
		}
		if slices.ContainsFunc(body, func(part sqlPart) bool { return part.word == "union" }) {
			continue
		}
		field := body[1:]
		for len(field) > 0 {
			end := slices.IndexFunc(field, func(n sqlPart) bool { return n.word == "," })
			if end < 0 {
				end = len(field)
			}
			if end >= 3 && field.word(end-2) == "as" && field[:end-2].bound() {
				out[p[i].word] = append(out[p[i].word], field[end-1].word)
			}
			field = field[min(len(field), end+1):]
		}
	}
	return out
}

func (p sqlParts) inputs(bound map[string][]string) []string {
	var columns []string
	from := false
	for i, item := range p {
		switch item.word {
		case "from":
			if i+2 == len(p) {
				columns = append(columns, bound[p.word(i+1)]...)
			}
			from = true
		case "where", "group", "order", "limit", "union":
			from = false
		case "json_each":
			if !from || p.word(i+1) != "(" || !slices.Contains([]string{"from", "join", ","}, p.word(i-1)) {
				continue
			}
			j := i + 2
			if p.word(j) == "as" {
				j++
			}
			switch alias := p.word(j); alias {
			case "", "where", "order", "group", "limit", ",":
				columns = append(columns, "value")
			default:
				columns = append(columns, alias+" . value")
			}
		}
	}
	return columns
}

// CASE arms are lazy in SQLite. A separate result column, sibling WHEN,
// or another SELECT using the same alias cannot guard this extraction.
func (p sqlParts) extractions(bound map[string][]string, inputs, guards []string, visit func(string, bool)) {
	if p.word(0) == "select" || p.word(0) == "with" {
		for i, part := range p {
			switch part.word {
			case "union", "except", "intersect":
				p[:i].extractions(bound, nil, nil, visit)
				p[i+1:].extractions(bound, nil, nil, visit)
				return
			}
		}
		inputs, guards = p.inputs(bound), nil
	}
	active := guards
	when := -1
	for i, item := range p {
		switch item.word {
		case "when":
			active, when = guards, i
		case "else":
			active = guards
		case "then":
			if p.word(0) == "when" && i == when+3 && p.word(when+1) == "json_valid" && p.word(when+2) == "(" {
				active = append(active, p[when+2].body.key())
			}
		case "(":
			if strings.Trim(p.word(i-1), "\"[]`") == "json_extract" {
				args := item.body
				comma := slices.IndexFunc(args, func(node sqlPart) bool { return node.word == "," })
				if comma < 0 {
					comma = len(args)
				}
				arg := args[:comma]
				if !arg.bound() && !slices.Contains(inputs, arg.key()) {
					visit(args.key(), slices.Contains(active, arg.key()))
				}
			}
		}
		if len(item.body) > 0 {
			item.body.extractions(bound, inputs, active, visit)
		}
	}
}

// Each exception covers one known call, including its complete input and
// JSON path. Removing it or adding another call changes the inventory.
func reviewedExtractions() []invariants.Exemption {
	var out []invariants.Exemption
	add := func(owner, query, input string, paths ...string) {
		seen := map[string]int{}
		for _, field := range paths {
			seen[field]++
			key := fmt.Sprintf("%s:%s , %s:%d", query, input, field, seen[field])
			out = append(out, invariants.Exemption{Call: "check", Finding: "violation", Key: key, Reason: owner})
		}
	}
	add("hitl/approval_review.go reads review payloads", "approval_review.sql:ApprovalReviewSuppressed",
		"c . payload_json", "'$.review_chat'", "'$.review_message'", "'$.review_direction'")
	for _, name := range []string{"BriefingActionOutput", "BriefingWorkerFinalOutput"} {
		add("briefingstore/causal.go reads reasoning text", "briefing_evidence.sql:"+name,
			"m . reasoning_json", "'$.text'", "'$.text'", "'$.text'")
	}
	for _, name := range []string{"BriefingCallResult", "BriefingResultsBetween"} {
		add("briefingstore/causal.go projects tool results", "briefing_evidence.sql:"+name,
			"tool_result_json", "'$.tool'", "'$.outcome'", "'$.content'")
	}
	add("briefingstore/targets.go reads approved rationales", "briefings.sql:BriefingApprovedRationale",
		"payload_json", "'$.ai_rationale'", "'$.tool_call_id'", "'$.ai_rationale'")
	add("session/store/source_delivery.go looks up source handles", "evidence_records.sql:FindSourceDeliveryHandle",
		"line_ranges", "'$.source_delivery.response_id'", "'$.source_delivery.delivery_id'", "'$.source_delivery.source.SHA256'",
		"'$.source_delivery.source.SourceID'", "'$.source_delivery.source.Revision'", "'$.source_delivery.source_start_byte'", "'$.source_delivery.source_end_byte'")
	add("workflow/persistence/session_scaffold.go reads launch markers", "session_workflows.sql:ListUnfinishedBlueprintLaunches",
		"nullif (scaffold . vars_json , '')", "cast (sqlc . arg (marker_path) as text)")
	add("session/store/turn_sql_recovery.go checks completed attempts", "turn_recovery.sql:ListUnpublishedTurnAttempts",
		"a . checkpoint_json", "'$.provider_completed_attempt_id'", "'$.provider_completed_output_id'", "'$.provider_completed_output_id'", "'$.provider_completed_output_id'")
	add("session/store/turn_sql_recovery.go finalizes from active checkpoints", "turn_recovery.sql:CompleteFinalizingTurnsForSession",
		"(select checkpoint_json from turn_attempts where turn_attempts . id = turns . active_attempt_id)", "'$.final_output_id'", "'$.result'")
	add("session/store/sql_transcript_write.go updates only rows selected by a guarded message ID", "recovery_rescreen.sql:RescreenPendingMessageEvents",
		"data_json", "'$.seq'")
	add("session/store/program_observation.go refuses unreadable custody records", "evidence_records.sql:MaxCustodySeq",
		"line_ranges", "'$.custody_seq'", "'$.custody_seq'")
	add("security/store reads object members of a validated array", "security_full_passes.sql:ListFullPassMemberObligations",
		"root . value", "'$.canonical_path'", "'$.snapshot_id'", "'$.canonical_path'")
	add("worker/branch_disposal.go must not miss an unreadable result that keeps changes", "worker_jobs.sql:ListWorkerJobsWithChangesInWorkspace",
		"nullif (result_json , '')", "'$.change_report.changes_in_workspace'")
	add("worker/result_lineage.go refuses a chat whose write jobs cannot be listed", "workers.sql:ListSessionWriteResults",
		"nullif (j . scope_json , '')", "'$.mode'")
	add("workerlane must not start from the project when the requested base is unreadable", "workers.sql:GetWorkerStartBase",
		"nullif (j . scope_json , '')", "'$.base_overlay_id'", "'$.base_overlay_id'")
	add("worker/settlement_continuation.go must not miss an unreadable result", "workers.sql:CountWorkerUnhandledResults",
		"nullif (res . result_json , '')", "'$.provenance'")
	add("worker/settlement_continuation.go must not miss an unreadable result", "workers.sql:ListWorkerUnhandledResultHandles",
		"nullif (res . result_json , '')", "'$.provenance'")
	return out
}
