package queryengine

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/sqlshape"
)

// BuiltinKind distinguishes bash 5.1 job waits from host query/handle waits.
type BuiltinKind string

const (
	BuiltinBashJobWait  BuiltinKind = "bash_job_wait"
	BuiltinHandleWait   BuiltinKind = "handle_wait"
	BuiltinQueryWait    BuiltinKind = "query_wait"
	BuiltinSubscribe    BuiltinKind = "subscribe"
	BuiltinSubscribeCtl BuiltinKind = "subscribe_control"
)

// ParsedBuiltin is the typed result of parsing a `wait` or `subscribe` argv.
type ParsedBuiltin struct {
	Kind      BuiltinKind
	// Bash job wait fields (when Kind == BuiltinBashJobWait).
	WaitNext  bool   // -n
	WaitVar   string // -p VAR
	JobIDs    []string
	// Handle wait / control fields.
	Handle    string
	ControlOp string // stop | pause | resume | deliver
	// Query wait / subscribe fields.
	Database  string // empty means default "$db/records.db" for wait when records row exists
	SQL       string
	Mode      sqlshape.Mode
	On        []sqlshape.Transition
	Keys      []string
	Since     sqlshape.Since
	Params    []sqlshape.ParamValue
	Attached  map[string]string
	Preview   bool
	Repeat    bool
	Deliver   string // collect | wake
	Expires   string
	Standing  bool
}

// ParseWaitArgs parses the arguments following `wait` (argv[1:]).
// Bash 5.1 forms (`wait`, `wait 123`, `wait -n`, `wait -n -p won 1 2`) return
// BuiltinBashJobWait unchanged. Host SQL forms and `wait <handle>` return
// BuiltinQueryWait or BuiltinHandleWait.
func ParseWaitArgs(args []string, hasRecordsDB bool) (ParsedBuiltin, *sqlshape.Refusal, error) {
	if len(args) == 0 {
		return ParsedBuiltin{Kind: BuiltinBashJobWait}, nil, nil
	}
	// Detect bash 5.1 `wait -n [-p var] [id ...]`
	if args[0] == "-n" || args[0] == "-p" {
		return parseBashJobWait(args), nil, nil
	}
	// Detect whether any query/subscription flags are present.
	hasQueryFlag := false
	for _, a := range args {
		switch a {
		case "--new", "--change", "--on", "--key", "--since", "--param", "--attach", "--preview":
			hasQueryFlag = true
		}
	}
	if !hasQueryFlag {
		// Single handle: `wait watch#1` (non-numeric, not starting with SELECT/WITH)
		if len(args) == 1 && isWatchHandle(args[0]) {
			return ParsedBuiltin{Kind: BuiltinHandleWait, Handle: args[0]}, nil, nil
		}
		// All numeric/job-id args -> bash job wait
		if allJobIDs(args) {
			return parseBashJobWait(args), nil, nil
		}
		// Single SELECT without explicit database operand -> default "$db/records.db"
		if len(args) == 1 && looksLikeSQL(args[0]) {
			if !hasRecordsDB {
				return ParsedBuiltin{}, nil, fmt.Errorf("database operand is required when session has no records database")
			}
			return ParsedBuiltin{
				Kind:     BuiltinQueryWait,
				Database: "$db/records.db",
				SQL:      args[0],
				Mode:     sqlshape.ModeSatisfied,
				Attached: map[string]string{},
			}, nil, nil
		}
	}
	return parseQueryBuiltin(BuiltinQueryWait, args, hasRecordsDB)
}

// ParseSubscribeArgs parses the arguments following `subscribe` (argv[1:]).
func ParseSubscribeArgs(args []string) (ParsedBuiltin, *sqlshape.Refusal, error) {
	if len(args) == 0 {
		return ParsedBuiltin{}, nil, fmt.Errorf("subscribe requires arguments")
	}
	// Effect forms: subscribe --stop|--pause|--resume <handle>, subscribe --deliver <mode> <handle>
	switch args[0] {
	case "--stop", "--pause", "--resume":
		if len(args) != 2 {
			return ParsedBuiltin{}, nil, fmt.Errorf("subscribe %s requires one handle", args[0])
		}
		return ParsedBuiltin{
			Kind:      BuiltinSubscribeCtl,
			ControlOp: strings.TrimPrefix(args[0], "--"),
			Handle:    args[1],
		}, nil, nil
	case "--deliver":
		if len(args) == 3 && isWatchHandle(args[2]) {
			return ParsedBuiltin{
				Kind:      BuiltinSubscribeCtl,
				ControlOp: "deliver",
				Deliver:   args[1],
				Handle:    args[2],
			}, nil, nil
		}
	}
	return parseQueryBuiltin(BuiltinSubscribe, args, false)
}

func parseQueryBuiltin(kind BuiltinKind, args []string, allowDefaultRecords bool) (ParsedBuiltin, *sqlshape.Refusal, error) {
	out := ParsedBuiltin{
		Kind:     kind,
		Mode:     sqlshape.ModeSatisfied,
		Attached: map[string]string{},
	}
	modeSet := false
	var positional []string

	for i := 0; i < len(args); i++ {
		a := args[i]
		switch a {
		case "--new":
			if modeSet {
				return ParsedBuiltin{}, nil, fmt.Errorf("cannot combine --new with another mode flag")
			}
			out.Mode = sqlshape.ModeOccurrence
			modeSet = true
		case "--change":
			if modeSet {
				return ParsedBuiltin{}, nil, fmt.Errorf("cannot combine --change with another mode flag")
			}
			out.Mode = sqlshape.ModeChange
			modeSet = true
		case "--on":
			if i+1 >= len(args) {
				return ParsedBuiltin{}, nil, fmt.Errorf("--on requires a comma-separated transition list")
			}
			i++
			for _, part := range strings.Split(args[i], ",") {
				t := sqlshape.Transition(strings.TrimSpace(part))
				if t != "" {
					out.On = append(out.On, t)
				}
			}
		case "--key":
			if i+1 >= len(args) {
				return ParsedBuiltin{}, nil, fmt.Errorf("--key requires a comma-separated column list")
			}
			i++
			for _, part := range strings.Split(args[i], ",") {
				k := strings.TrimSpace(part)
				if k != "" {
					out.Keys = append(out.Keys, k)
				}
			}
		case "--since":
			if i+1 >= len(args) {
				return ParsedBuiltin{}, nil, fmt.Errorf("--since requires start, retained, or open")
			}
			i++
			s := sqlshape.Since(strings.TrimSpace(args[i]))
			if s != sqlshape.SinceStart && s != sqlshape.SinceRetained && s != sqlshape.SinceOpen {
				return ParsedBuiltin{}, nil, fmt.Errorf("invalid --since value %q", args[i])
			}
			out.Since = s
		case "--param":
			if i+1 >= len(args) {
				return ParsedBuiltin{}, &sqlshape.Refusal{
					Code:   "WATCH_QUERY_UNWATCHABLE",
					Reason: sqlshape.RefusalParameters,
					Detail: "--param requires an SQL literal",
				}, nil
			}
			i++
			pv, err := sqlshape.ParseSQLLiteral(args[i])
			if err != nil {
				return ParsedBuiltin{}, &sqlshape.Refusal{
					Code:   "WATCH_QUERY_UNWATCHABLE",
					Reason: sqlshape.RefusalParameters,
					Detail: err.Error(),
				}, nil
			}
			out.Params = append(out.Params, pv)
		case "--attach":
			if i+1 >= len(args) {
				return ParsedBuiltin{}, nil, fmt.Errorf("--attach requires <alias>=<database>")
			}
			i++
			alias, dbOp, ok := strings.Cut(args[i], "=")
			alias = strings.TrimSpace(alias)
			dbOp = strings.TrimSpace(dbOp)
			if !ok || alias == "" || dbOp == "" {
				return ParsedBuiltin{}, nil, fmt.Errorf("--attach requires <alias>=<database>")
			}
			if _, dup := out.Attached[alias]; dup {
				return ParsedBuiltin{}, &sqlshape.Refusal{
					Code:     "WATCH_QUERY_UNWATCHABLE",
					Reason:   sqlshape.RefusalCrossDatabase,
					Relation: alias,
					Detail:   "duplicate --attach alias",
				}, nil
			}
			out.Attached[alias] = dbOp
		case "--preview":
			out.Preview = true
		case "--repeat":
			if kind != BuiltinSubscribe {
				return ParsedBuiltin{}, nil, fmt.Errorf("--repeat is valid only for subscribe")
			}
			out.Repeat = true
		case "--deliver":
			if kind != BuiltinSubscribe {
				return ParsedBuiltin{}, nil, fmt.Errorf("--deliver is valid only for subscribe")
			}
			if i+1 >= len(args) {
				return ParsedBuiltin{}, nil, fmt.Errorf("--deliver requires collect or wake")
			}
			i++
			if args[i] != "collect" && args[i] != "wake" {
				return ParsedBuiltin{}, nil, fmt.Errorf("invalid --deliver mode %q", args[i])
			}
			out.Deliver = args[i]
		case "--expires":
			if kind != BuiltinSubscribe {
				return ParsedBuiltin{}, nil, fmt.Errorf("--expires is valid only for subscribe")
			}
			if i+1 >= len(args) {
				return ParsedBuiltin{}, nil, fmt.Errorf("--expires requires a timestamp or duration")
			}
			i++
			out.Expires = args[i]
		case "--standing":
			if kind != BuiltinSubscribe {
				return ParsedBuiltin{}, nil, fmt.Errorf("--standing is valid only for subscribe")
			}
			out.Standing = true
		default:
			if strings.HasPrefix(a, "-") && len(positional) == 0 {
				return ParsedBuiltin{}, nil, fmt.Errorf("unknown flag %q", a)
			}
			positional = append(positional, a)
		}
	}

	switch len(positional) {
	case 2:
		out.Database = positional[0]
		out.SQL = positional[1]
	case 1:
		if kind == BuiltinQueryWait && allowDefaultRecords {
			out.Database = "$db/records.db"
			out.SQL = positional[0]
		} else {
			return ParsedBuiltin{}, nil, fmt.Errorf("%s requires <database> \"<SELECT>\"", kind)
		}
	default:
		return ParsedBuiltin{}, nil, fmt.Errorf("%s requires <database> \"<SELECT>\"", kind)
	}
	return out, nil, nil
}

func parseBashJobWait(args []string) ParsedBuiltin {
	out := ParsedBuiltin{Kind: BuiltinBashJobWait}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-n":
			out.WaitNext = true
		case "-p":
			if i+1 < len(args) {
				i++
				out.WaitVar = args[i]
			}
		default:
			out.JobIDs = append(out.JobIDs, args[i])
		}
	}
	return out
}

func isWatchHandle(s string) bool {
	return strings.HasPrefix(s, "watch#") || strings.HasPrefix(s, "w_")
}

func allJobIDs(args []string) bool {
	for _, a := range args {
		if a == "" {
			return false
		}
		for i := 0; i < len(a); i++ {
			if a[i] < '0' || a[i] > '9' {
				return false
			}
		}
	}
	return len(args) > 0
}

func looksLikeSQL(s string) bool {
	upper := strings.ToUpper(strings.TrimSpace(s))
	return strings.HasPrefix(upper, "SELECT") || strings.HasPrefix(upper, "WITH")
}

// ParkedReasonInput carries strictly typed facts for DeriveParkedReason (SD21 §1d).
// Never pass raw model text or SQL literals here.
type ParkedReasonInput struct {
	Kind      BuiltinKind
	Database  string   // listed database operand (e.g. "$db/records.db")
	Relations []string // resolved read-set relations from authorizer
	Handle    string
	Sleep     time.Duration
	JobIDs    []string
}

// DeriveParkedReason produces a sentence-case reason string for Den strictly
// from typed facts (SD21 §1d).
func DeriveParkedReason(in ParkedReasonInput) string {
	switch in.Kind {
	case BuiltinQueryWait:
		dbName := filepath.Base(in.Database)
		if dbName == "" || dbName == "." {
			dbName = "records.db"
		}
		if len(in.Relations) > 0 {
			return fmt.Sprintf("Waiting on %s in %s", strings.Join(in.Relations, ", "), dbName)
		}
		return fmt.Sprintf("Waiting on %s", dbName)
	case BuiltinHandleWait:
		return fmt.Sprintf("Waiting on %s", in.Handle)
	case BuiltinBashJobWait:
		if len(in.JobIDs) > 0 {
			return fmt.Sprintf("Waiting on jobs %s", strings.Join(in.JobIDs, ", "))
		}
		return "Waiting on background jobs"
	default:
		if in.Sleep > 0 {
			return fmt.Sprintf("Sleeping for %s", in.Sleep.Round(time.Second))
		}
		return "Waiting"
	}
}

// BuildResumeCommand renders the exact command to resume an interrupted parked
// wait with its remaining timeout, typed parameters, and unexecuted remainder
// (SD21 §1d). When screened is true, the SQL statement is omitted so sensitive
// literals are never echoed.
func BuildResumeCommand(p ParsedBuiltin, remainingTimeout time.Duration, remainder string, screened bool) string {
	var parts []string
	if remainingTimeout > 0 {
		secs := int64(remainingTimeout.Seconds())
		if secs < 1 {
			secs = 1
		}
		parts = append(parts, "timeout", fmt.Sprintf("%ds", secs))
	}
	parts = append(parts, "wait")
	switch p.Mode {
	case sqlshape.ModeOccurrence:
		parts = append(parts, "--new")
		if p.Since != "" && p.Since != sqlshape.SinceStart {
			parts = append(parts, "--since", string(p.Since))
		}
	case sqlshape.ModeChange:
		parts = append(parts, "--change")
		if len(p.On) > 0 {
			vals := make([]string, len(p.On))
			for i, t := range p.On {
				vals[i] = string(t)
			}
			parts = append(parts, "--on", strings.Join(vals, ","))
		}
		if len(p.Keys) > 0 {
			parts = append(parts, "--key", strings.Join(p.Keys, ","))
		}
	}
	if !screened {
		for _, pv := range p.Params {
			parts = append(parts, "--param", sqlshape.FormatParamFlag(pv))
		}
	}
	for alias, dbOp := range p.Attached {
		parts = append(parts, "--attach", fmt.Sprintf("%s=%s", alias, sqlshape.ShellQuote(dbOp)))
	}
	if p.Database != "" {
		parts = append(parts, fmt.Sprintf("%q", p.Database))
	}
	if !screened && p.SQL != "" {
		parts = append(parts, fmt.Sprintf("%q", p.SQL))
	}
	line := strings.Join(parts, " ")
	if rem := strings.TrimSpace(remainder); rem != "" {
		line += " " + rem
	}
	return line
}
