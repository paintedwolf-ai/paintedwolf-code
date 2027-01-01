package queryengine

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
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

func (k BuiltinKind) command() string {
	if k == BuiltinSubscribe {
		return "subscribe"
	}
	return "wait"
}

// ParsedBuiltin is the typed result of parsing a `wait` or `subscribe` argv.
type ParsedBuiltin struct {
	Kind BuiltinKind
	// Bash job wait fields (when Kind == BuiltinBashJobWait).
	WaitNext bool // -n
	JobIDs   []string
	// Handle wait / control fields.
	Handle    string
	ControlOp string // stop | pause | resume | deliver
	// Query wait / subscribe fields.
	Database string // empty when the program named none: RecordsDatabase
	SQL      string
	Mode     sqlshape.Mode
	On       []sqlshape.Transition
	Keys     []string
	Since    sqlshape.Since
	Params   []sqlshape.ParamValue
	Attached map[string]string
	Preview  bool
	Repeat   bool
	Deliver  DeliveryMode
	Expires  string
}

// UsageError is an argument that a command does not take. It is empty when the
// arguments as a whole do not fit the command's form.
type UsageError struct {
	Word     string
	Expected string
}

func (e *UsageError) Error() string {
	if e.Word == "" {
		return "the arguments do not fit the command's form"
	}
	return fmt.Sprintf("%q: expected %s", e.Word, e.Expected)
}

// ExpiryForm is what --expires takes.
const ExpiryForm = "a duration such as 30m, or a later time with its zone such as 2030-01-31T09:00:00Z"

const sqlLiteralForm = "one SQL value, such as 5, 'text' or NULL"

// DatabaseAddressPrefix starts the address under which a watch keeps a named
// database. It holds in every program, unlike the path a shell expands it to.
const DatabaseAddressPrefix = "$db/"

// RecordsDatabase is the database a wait reads when it names none.
const RecordsDatabase = DatabaseAddressPrefix + "records.db"

// ParseWaitArgs parses the arguments following `wait` (argv[1:]).
// Bash 5.1 forms (`wait`, `wait 123`, `wait -n`) return
// BuiltinBashJobWait unchanged. Host SQL forms and `wait <handle>` return
// BuiltinQueryWait or BuiltinHandleWait.
func ParseWaitArgs(args []string, hasRecordsDB bool) (ParsedBuiltin, error) {
	if len(args) == 0 {
		return ParsedBuiltin{Kind: BuiltinBashJobWait}, nil
	}
	// Detect whether any query/subscription flags are present.
	hasQueryFlag := false
	for _, a := range args {
		switch a {
		case "--new", "--change", "--on", "--key", "--since", "--param", "--attach", "--preview":
			hasQueryFlag = true
		}
	}
	// Detect `wait [-n] [--] [id ...]` and reject unsupported short options.
	if !hasQueryFlag && strings.HasPrefix(args[0], "-") && !strings.HasPrefix(args[0], "--") {
		parsed, err := parseBashJobWait(args)
		if err != nil {
			return ParsedBuiltin{}, err
		}
		return parsed, nil
	}
	if !hasQueryFlag {
		// Single handle: `wait watch#1` or `wait w_<uuid>` (non-numeric, not starting with SELECT/WITH)
		if len(args) == 1 && isWatchHandle(args[0]) {
			return ParsedBuiltin{Kind: BuiltinHandleWait, Handle: args[0]}, nil
		}
		// All numeric or %jobspec args -> bash job wait
		if allJobIDs(args) {
			parsed, err := parseBashJobWait(args)
			if err != nil {
				return ParsedBuiltin{}, err
			}
			return parsed, nil
		}
		// A single SELECT names no database.
		if len(args) == 1 && looksLikeSQL(args[0]) {
			if !hasRecordsDB {
				return ParsedBuiltin{}, &UsageError{args[0], "a database before the query"}
			}
			return ParsedBuiltin{
				Kind:     BuiltinQueryWait,
				SQL:      args[0],
				Mode:     sqlshape.ModeSatisfied,
				Attached: map[string]string{},
			}, nil
		}
	}
	return parseQueryBuiltin(BuiltinQueryWait, args, hasRecordsDB)
}

// ParseSubscribeArgs parses the arguments following `subscribe` (argv[1:]).
func ParseSubscribeArgs(args []string) (ParsedBuiltin, error) {
	if len(args) == 0 {
		return ParsedBuiltin{}, &UsageError{}
	}
	// Effect forms: subscribe --stop|--pause|--resume <handle>, subscribe --deliver <mode> <handle>
	switch args[0] {
	case "--stop", "--pause", "--resume":
		if len(args) != 2 {
			return ParsedBuiltin{}, &UsageError{args[0], "one handle after it"}
		}
		return ParsedBuiltin{
			Kind:      BuiltinSubscribeCtl,
			ControlOp: strings.TrimPrefix(args[0], "--"),
			Handle:    args[1],
		}, nil
	case "--deliver":
		if len(args) == 3 && isWatchHandle(args[2]) {
			if !DeliveryMode(args[1]).Valid() {
				return ParsedBuiltin{}, &UsageError{args[1], "collect or wake"}
			}
			return ParsedBuiltin{
				Kind:      BuiltinSubscribeCtl,
				ControlOp: "deliver",
				Deliver:   DeliveryMode(args[1]),
				Handle:    args[2],
			}, nil
		}
	}
	return parseQueryBuiltin(BuiltinSubscribe, args, false)
}

func parseQueryBuiltin(kind BuiltinKind, args []string, allowDefaultRecords bool) (ParsedBuiltin, error) {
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
				return ParsedBuiltin{}, &UsageError{a, "only one of --new and --change"}
			}
			out.Mode = sqlshape.ModeOccurrence
			modeSet = true
		case "--change":
			if modeSet {
				return ParsedBuiltin{}, &UsageError{a, "only one of --new and --change"}
			}
			out.Mode = sqlshape.ModeChange
			modeSet = true
		case "--on":
			if i+1 >= len(args) {
				return ParsedBuiltin{}, &UsageError{a, "changes after it, such as added,removed"}
			}
			i++
			for _, part := range strings.Split(args[i], ",") {
				t := sqlshape.Transition(strings.TrimSpace(part))
				if t == "" {
					continue
				}
				if !t.Known() {
					return ParsedBuiltin{}, &UsageError{string(t), "added, removed or updated"}
				}
				out.On = append(out.On, t)
			}
		case "--key":
			if i+1 >= len(args) {
				return ParsedBuiltin{}, &UsageError{a, "columns after it, such as id"}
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
				return ParsedBuiltin{}, &UsageError{a, "start, retained or open after it"}
			}
			i++
			s := sqlshape.Since(strings.TrimSpace(args[i]))
			if s != sqlshape.SinceStart && s != sqlshape.SinceRetained && s != sqlshape.SinceOpen {
				return ParsedBuiltin{}, &UsageError{args[i], "start, retained or open"}
			}
			out.Since = s
		case "--param":
			if i+1 >= len(args) {
				return ParsedBuiltin{}, &UsageError{a, sqlLiteralForm}
			}
			i++
			pv, err := sqlshape.ParseSQLLiteral(args[i])
			if err != nil {
				return ParsedBuiltin{}, &UsageError{args[i], sqlLiteralForm}
			}
			out.Params = append(out.Params, pv)
		case "--attach":
			if i+1 >= len(args) {
				return ParsedBuiltin{}, &UsageError{a, "a name and a database after --attach, such as other=DATABASE"}
			}
			i++
			alias, dbOp, ok := strings.Cut(args[i], "=")
			alias = strings.TrimSpace(alias)
			dbOp = strings.TrimSpace(dbOp)
			if !ok || alias == "" || dbOp == "" {
				return ParsedBuiltin{}, &UsageError{args[i], "a name and a database after --attach, such as other=DATABASE"}
			}
			if _, dup := out.Attached[alias]; dup {
				return ParsedBuiltin{}, &UsageError{args[i], "a name that no other --attach gives"}
			}
			out.Attached[alias] = dbOp
		case "--preview":
			out.Preview = true
		case "--repeat":
			if kind != BuiltinSubscribe {
				return ParsedBuiltin{}, &UsageError{a, "an option of wait"}
			}
			out.Repeat = true
		case "--deliver":
			if kind != BuiltinSubscribe {
				return ParsedBuiltin{}, &UsageError{a, "an option of wait"}
			}
			if i+1 >= len(args) {
				return ParsedBuiltin{}, &UsageError{a, "collect or wake after it"}
			}
			i++
			if !DeliveryMode(args[i]).Valid() {
				return ParsedBuiltin{}, &UsageError{args[i], "collect or wake"}
			}
			out.Deliver = DeliveryMode(args[i])
		case "--expires":
			if kind != BuiltinSubscribe {
				return ParsedBuiltin{}, &UsageError{a, "an option of wait"}
			}
			if i+1 >= len(args) {
				return ParsedBuiltin{}, &UsageError{a, "a duration or a time after it"}
			}
			i++
			if !IsValidExpirySpec(args[i]) {
				return ParsedBuiltin{}, &UsageError{args[i], ExpiryForm}
			}
			out.Expires = args[i]
		default:
			if strings.HasPrefix(a, "-") && len(positional) == 0 {
				return ParsedBuiltin{}, &UsageError{a, "an option of " + kind.command()}
			}
			positional = append(positional, a)
		}
	}

	if out.Mode != sqlshape.ModeChange && (len(out.On) > 0 || len(out.Keys) > 0) {
		return ParsedBuiltin{}, &UsageError{"--on", "--change beside --on or --key"}
	}
	if len(out.Keys) == 0 && slices.Contains(out.On, sqlshape.TransitionUpdated) {
		return ParsedBuiltin{}, &UsageError{string(sqlshape.TransitionUpdated), "--key beside it, because the key tells which row was updated"}
	}
	if out.Mode != sqlshape.ModeOccurrence && out.Since != "" {
		return ParsedBuiltin{}, &UsageError{"--since", "--new beside it"}
	}

	switch len(positional) {
	case 2:
		out.Database = positional[0]
		out.SQL = positional[1]
	case 1:
		if kind == BuiltinQueryWait && allowDefaultRecords {
			out.SQL = positional[0]
		} else {
			return ParsedBuiltin{}, &UsageError{}
		}
	default:
		return ParsedBuiltin{}, &UsageError{}
	}
	return out, nil
}

// IsValidExpirySpec validates a subscribe --expires value: either a positive
// duration (Go duration or simple <num>[s|m|h|d]) or an RFC3339 timestamp.
func IsValidExpirySpec(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if _, err := time.Parse(time.RFC3339, s); err == nil {
		return true
	}
	if d, err := time.ParseDuration(s); err == nil {
		return d > 0
	}
	if strings.HasSuffix(s, "d") && len(s) > 1 {
		days := s[:len(s)-1]
		for i := 0; i < len(days); i++ {
			if days[i] < '0' || days[i] > '9' {
				return false
			}
		}
		return days != "0"
	}
	return false
}

func parseBashJobWait(args []string) (ParsedBuiltin, error) {
	out := ParsedBuiltin{Kind: BuiltinBashJobWait}
	endOfOpts := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !endOfOpts && a == "--" {
			endOfOpts = true
			continue
		}
		if !endOfOpts && strings.HasPrefix(a, "-") && len(a) > 1 {
			switch a {
			case "-n":
				out.WaitNext = true
			default:
				return ParsedBuiltin{}, &UsageError{a, "-n, a job or a handle"}
			}
			continue
		}
		out.JobIDs = append(out.JobIDs, a)
	}
	return out, nil
}

func isWatchHandle(s string) bool {
	return strings.HasPrefix(s, "watch#") || strings.HasPrefix(s, "w_")
}

// isJobRef reports whether a names a job: by its handle, its number, its process
// or as %job.
func isJobRef(a string) bool {
	if a == "" {
		return false
	}
	if uuid.Validate(a) == nil {
		return true
	}
	if a == "%" || a == "%%" || a == "%+" || a == "%-" {
		return true
	}
	if strings.HasPrefix(a, "%") && len(a) > 1 {
		rest := a[1:]
		for i := 0; i < len(rest); i++ {
			if rest[i] < '0' || rest[i] > '9' {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(a); i++ {
		if a[i] < '0' || a[i] > '9' {
			return false
		}
	}
	return true
}

func allJobIDs(args []string) bool {
	for _, a := range args {
		if !isJobRef(a) {
			return false
		}
	}
	return len(args) > 0
}

func looksLikeSQL(s string) bool {
	upper := strings.ToUpper(strings.TrimSpace(s))
	return strings.HasPrefix(upper, "SELECT") || strings.HasPrefix(upper, "WITH")
}
