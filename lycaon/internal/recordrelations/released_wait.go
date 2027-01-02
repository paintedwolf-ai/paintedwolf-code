package recordrelations

import (
	"encoding/json"
	"fmt"
	"math"
	"net"
	"slices"
	"strconv"
	"strings"
)

// CommandCall is the command that does what a call of a released tool asked
// for, when that work is no row: a wait, or a read of a job's output.
type CommandCall struct {
	Command string
	// Words is the command that the caller must be allowed to run.
	Words []string
	// Reads names the relations it reads.
	Reads []Name
	// Unplaced names the call's arguments that the command does not carry, sorted.
	Unplaced []string
}

const (
	releasedWait   = "wait"
	releasedOutput = "command_output"
	// releasedWaitMS is how long a released wait without a length lasted.
	releasedWaitMS = 60000
)

// CommandForms names the programs that do a released tool's work when it is no
// row, and whether tool is one.
func CommandForms(tool string) ([]string, bool) {
	switch tool {
	case releasedWait:
		return []string{"wait", "sleep"}, true
	case releasedOutput, "held_result":
		return []string{"sqlite3", "tail"}, true
	case "held_stop":
		return []string{"kill", "pkill"}, true
	}
	return nil, false
}

// CommandForCall writes the call as the command that stands for it, on the
// records database as database names it. It reports false for a call whose
// arguments make none.
func CommandForCall(tool string, args map[string]any, database string) (CommandCall, bool) {
	switch tool {
	case releasedWait:
		return waitForCall(args, database)
	case releasedOutput:
		return outputForCall(args, database)
	}
	return CommandCall{}, false
}

func waitForCall(args map[string]any, database string) (CommandCall, bool) {
	limit, limited := argumentInt(args["timeout_ms"])
	seconds := strconv.FormatInt((limit+999)/1000, 10)
	conditions, _ := args["conditions"].([]any)
	placed := []string{"timeout_ms", "reason", "until_complete"}
	if len(conditions) == 0 {
		if args["resume"] != nil {
			return CommandCall{}, false
		}
		if !limited {
			seconds = strconv.Itoa(releasedWaitMS / 1000)
		}
		return CommandCall{Command: "sleep " + seconds, Words: []string{"sleep", seconds}, Unplaced: unplacedBut(args, placed...)}, true
	}
	first, _ := conditions[0].(map[string]any)
	call, ok := waitForCondition(first, database)
	if !ok {
		return CommandCall{}, false
	}
	if limited {
		call.Command = "timeout " + seconds + " " + call.Command
		call.Words = append([]string{"timeout", seconds}, call.Words...)
	}
	call.Unplaced = append(call.Unplaced, unplacedBut(args, append(placed, "conditions")...)...)
	for i := 1; i < len(conditions); i++ {
		call.Unplaced = append(call.Unplaced, fmt.Sprintf("conditions[%d]", i))
	}
	slices.Sort(call.Unplaced)
	return call, true
}

// waitForCondition writes one condition of a released wait.
func waitForCondition(condition map[string]any, database string) (CommandCall, bool) {
	kind, _ := condition["kind"].(string)
	handles := names(condition["handles"])
	query := func(sql string, reads ...Name) (CommandCall, bool) {
		return CommandCall{
			Command: "wait " + database + " " + shellQuoted(sql), Words: []string{"wait", database, sql}, Reads: reads,
		}, true
	}
	requirement := func(kind, state string) (CommandCall, bool) {
		return query("SELECT id, subject FROM requirements WHERE kind = "+literal(kind)+" AND state = "+literal(state), Requirements)
	}
	endpoint := func(target, protocol string, placed ...string) (CommandCall, bool) {
		filter := " AND protocol = " + literal(protocol)
		if protocol == "http" {
			method, _ := condition["method"].(string)
			if method == "" {
				method = "GET"
			}
			filter += " AND method = " + literal(method)
		}
		call, ok := query("SELECT target, status FROM endpoint_readiness WHERE target = "+literal(target)+filter+" AND ready", EndpointReadiness)
		for _, name := range unplacedBut(condition, append(placed, "kind")...) {
			call.Unplaced = append(call.Unplaced, "conditions[0]."+name)
		}
		return call, ok
	}
	switch kind {
	case "next_worker_done":
		if len(handles) == 0 {
			return query("SELECT reason, subject FROM requirements WHERE kind = 'workers_idle' AND reason <> 'workers_running'", Requirements)
		}
		const ended = "state = 'done' AND NOT carries_on AND NOT accounted"
		return query("SELECT id, outcome FROM tasks WHERE id IN (SELECT latest_task_id FROM workers WHERE name IN ("+literals(handles)+")) AND "+ended, Tasks, Workers)
	case "all_workers_idle":
		return query("SELECT state, reason FROM requirements WHERE kind = 'workers_idle' AND state IN ('met', 'blocked')", Requirements)
	case "scan_done":
		return requirement("scans_settled", "met")
	case "overlay_promote_pending":
		return requirement("promotion", "open")
	case "process_done":
		words := []string{"wait", "-n"}
		if len(handles) == 1 {
			words = words[:1]
		}
		for _, handle := range handles {
			if strings.ContainsFunc(handle, func(r rune) bool { return !isIdentifierRune(r) }) {
				return CommandCall{}, false
			}
		}
		words = append(words, handles...)
		return CommandCall{Command: strings.Join(words, " "), Words: words}, true
	case "http_ready":
		url, _ := condition["url"].(string)
		if url == "" {
			return CommandCall{}, false
		}
		return endpoint(url, "http", "url", "method")
	case "port_ready":
		port, ok := argumentInt(condition["port"])
		host, _ := condition["host"].(string)
		if !ok {
			return CommandCall{}, false
		}
		if host == "" {
			host = "localhost"
		}
		return endpoint(net.JoinHostPort(host, strconv.FormatInt(port, 10)), "tcp", "host", "port")
	}
	return CommandCall{}, false
}

func outputForCall(args map[string]any, database string) (CommandCall, bool) {
	handle, _ := args["handle"].(string)
	if handle == "" {
		return CommandCall{}, false
	}
	after := ""
	if cursor, ok := argumentInt(args["cursor"]); ok && cursor > 0 {
		after = " AND end_offset > " + strconv.FormatInt(cursor, 10)
	}
	sql := "SELECT text, end_offset FROM output WHERE task_id = " + literal(handle) + after + " ORDER BY seq;\n" +
		"SELECT id, ended_at, exit_code, reason FROM process_details WHERE id = " + literal(handle) + ";"
	return CommandCall{
		Command: SQLiteCommand(database, sql), Words: []string{"sqlite3", database, sql},
		Reads: []Name{Output, ProcessDetails}, Unplaced: unplacedBut(args, "handle", "cursor"),
	}, true
}

func isIdentifierRune(r rune) bool {
	return r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'
}

// unplacedBut names the arguments a call gives beside the placed ones.
func unplacedBut(args map[string]any, placed ...string) []string {
	known := make(map[string]bool, len(placed))
	for _, name := range placed {
		known[name] = true
	}
	return unplaced(args, known)
}

func names(value any) []string {
	items, _ := value.([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		if name, ok := item.(string); ok && name != "" {
			out = append(out, name)
		}
	}
	return out
}

func literals(values []string) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = literal(value)
	}
	return strings.Join(quoted, ", ")
}

func literal(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }

// shellQuoted keeps sql as one word, readable with its own single quotes.
func shellQuoted(sql string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`").Replace(sql) + `"`
}

func argumentInt(value any) (int64, bool) {
	var text string
	switch v := value.(type) {
	case json.Number:
		text = v.String()
	case string:
		text = v
	case float64:
		if v != math.Trunc(v) || math.Abs(v) > 1<<53 {
			return 0, false
		}
		return int64(v), true
	case int:
		return int64(v), true
	case int64:
		return v, true
	default:
		return 0, false
	}
	number, err := strconv.ParseInt(text, 10, 64)
	return number, err == nil
}
