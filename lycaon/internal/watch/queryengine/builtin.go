package queryengine

import (
	"fmt"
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
	Kind BuiltinKind
	// Bash job wait fields (when Kind == BuiltinBashJobWait).
	WaitNext bool   // -n
	WaitVar  string // -p VAR
	JobIDs   []string
	// Handle wait / control fields.
	Handle    string
	ControlOp string // stop | pause | resume | deliver
	// Query wait / subscribe fields.
	Database string // empty means default "$db/records.db" for wait when records row exists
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

// DatabaseAddressPrefix starts the address under which a watch keeps a named
// database. It holds in every program, unlike the path a shell expands it to.
const DatabaseAddressPrefix = "$db/"

// RecordsDatabase is the database a wait reads when it names none.
const RecordsDatabase = DatabaseAddressPrefix + "records.db"

// ParseWaitArgs parses the arguments following `wait` (argv[1:]).
// Bash 5.1 forms (`wait`, `wait 123`, `wait -n`, `wait -n -p won 1 2`) return
// BuiltinBashJobWait unchanged. Host SQL forms and `wait <handle>` return
// BuiltinQueryWait or BuiltinHandleWait.
func ParseWaitArgs(args []string, hasRecordsDB bool) (ParsedBuiltin, *sqlshape.Refusal, error) {
	if len(args) == 0 {
		return ParsedBuiltin{Kind: BuiltinBashJobWait}, nil, nil
	}
	// Detect whether any query/subscription flags are present.
	hasQueryFlag := false
	for _, a := range args {
		switch a {
		case "--new", "--change", "--on", "--key", "--since", "--param", "--attach", "--preview":
			hasQueryFlag = true
		}
	}
	// Detect bash 5.1 `wait [-n] [-p var] [--] [id ...]` and reject unsupported short options.
	if !hasQueryFlag && strings.HasPrefix(args[0], "-") && !strings.HasPrefix(args[0], "--") {
		parsed, err := parseBashJobWait(args)
		if err != nil {
			return ParsedBuiltin{}, nil, err
		}
		return parsed, nil, nil
	}
	if !hasQueryFlag {
		// Single handle: `wait watch#1` or `wait w_<uuid>` (non-numeric, not starting with SELECT/WITH)
		if len(args) == 1 && isWatchHandle(args[0]) {
			return ParsedBuiltin{Kind: BuiltinHandleWait, Handle: args[0]}, nil, nil
		}
		// All numeric or %jobspec args -> bash job wait
		if allJobIDs(args) {
			parsed, err := parseBashJobWait(args)
			if err != nil {
				return ParsedBuiltin{}, nil, err
			}
			return parsed, nil, nil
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
				Deliver:   DeliveryMode(args[1]),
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
				if t == "" {
					continue
				}
				if !t.Known() {
					return ParsedBuiltin{}, nil, fmt.Errorf("invalid --on value %q", t)
				}
				out.On = append(out.On, t)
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
					Reason: sqlshape.RefusalParameters,
				}, nil
			}
			i++
			pv, err := sqlshape.ParseSQLLiteral(args[i])
			if err != nil {
				return ParsedBuiltin{}, &sqlshape.Refusal{
					Reason: sqlshape.RefusalParameters,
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
					Reason:   sqlshape.RefusalCrossDatabase,
					Relation: alias,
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
			if !DeliveryMode(args[i]).Valid() {
				return ParsedBuiltin{}, nil, fmt.Errorf("invalid --deliver mode %q", args[i])
			}
			out.Deliver = DeliveryMode(args[i])
		case "--expires":
			if kind != BuiltinSubscribe {
				return ParsedBuiltin{}, nil, fmt.Errorf("--expires is valid only for subscribe")
			}
			if i+1 >= len(args) {
				return ParsedBuiltin{}, nil, fmt.Errorf("--expires requires a timestamp or duration")
			}
			i++
			if !IsValidExpirySpec(args[i]) {
				return ParsedBuiltin{}, nil, fmt.Errorf("invalid --expires value %q", args[i])
			}
			out.Expires = args[i]
		default:
			if strings.HasPrefix(a, "-") && len(positional) == 0 {
				return ParsedBuiltin{}, nil, fmt.Errorf("unknown flag %q", a)
			}
			positional = append(positional, a)
		}
	}

	if out.Mode != sqlshape.ModeChange && (len(out.On) > 0 || len(out.Keys) > 0) {
		return ParsedBuiltin{}, nil, fmt.Errorf("--on and --key are valid only with --change")
	}
	if out.Mode != sqlshape.ModeOccurrence && out.Since != "" {
		return ParsedBuiltin{}, nil, fmt.Errorf("--since is valid only with --new")
	}

	switch len(positional) {
	case 2:
		out.Database = positional[0]
		out.SQL = positional[1]
	case 1:
		if kind == BuiltinQueryWait && allowDefaultRecords {
			out.SQL = positional[0]
		} else {
			return ParsedBuiltin{}, nil, fmt.Errorf("%s requires <database> \"<SELECT>\"", kind)
		}
	default:
		return ParsedBuiltin{}, nil, fmt.Errorf("%s requires <database> \"<SELECT>\"", kind)
	}
	return out, nil, nil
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
			case "-p":
				if i+1 >= len(args) || !isShellIdent(args[i+1]) {
					return ParsedBuiltin{}, fmt.Errorf("wait -p requires a valid shell variable name")
				}
				i++
				out.WaitVar = args[i]
			default:
				return ParsedBuiltin{}, fmt.Errorf("unsupported wait option %q", a)
			}
			continue
		}
		out.JobIDs = append(out.JobIDs, a)
	}
	return out, nil
}

func isShellIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

func isWatchHandle(s string) bool {
	return strings.HasPrefix(s, "watch#") || strings.HasPrefix(s, "w_")
}

func isJobRef(a string) bool {
	if a == "" {
		return false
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
