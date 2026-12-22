package queryengine

import "strings"

// LoopKind is the shell loop keyword.
type LoopKind string

const (
	LoopUntil LoopKind = "until"
	LoopWhile LoopKind = "while"
)

// EarlyWakeTriggerKind identifies what input change triggers re-evaluation of
// a qualifying polling loop's condition (SD21 §1c).
type EarlyWakeTriggerKind string

const (
	TriggerNone     EarlyWakeTriggerKind = ""
	TriggerFileTest EarlyWakeTriggerKind = "file_test"
	TriggerSQLite   EarlyWakeTriggerKind = "sqlite_nonempty"
)

// LoopSpec is the structured representation of a parsed shell loop (never raw text).
type LoopSpec struct {
	Kind              LoopKind
	BodyCommands      [][]string // parsed commands in loop body
	BodyHasAssignment bool
	ConditionArgv     []string // parsed condition argv
	ConditionPipeline bool     // true if condition is a pipeline (e.g. sqlite3 ... | grep -q .)
	// If ConditionArgv is `[ -n "$(sqlite3 <db> <sql>)" ]` or `[ -z "$(sqlite3 <db> <sql>)" ]`:
	SubCommandArgv []string
}

// EarlyWakePlan describes whether a polling loop's sleep may wake early and
// which condition outcome ends the loop (SD21 §1c).
type EarlyWakePlan struct {
	Qualifies       bool
	Trigger         EarlyWakeTriggerKind
	FilePath        string
	DatabaseOperand string
	SQL             string
	ExpectNonEmpty  bool // true for -n, false for -z
	WakeOnCondTrue  bool // true for until, false for while
}

// ClassifyEarlyWakeLoop applies SD21 §1c's strict structural rule:
//   - body must be strictly one `sleep <duration>` with no other statement and no assignment;
//   - condition must be strictly `test -e/-f <path>`, `[ -e/-f <path> ]`, or
//     `[ -n/-z "$(sqlite3 <db> "<SELECT>")" ]` (never bare sqlite3, never pipelines,
//     never curl/nc network probes).
func ClassifyEarlyWakeLoop(spec LoopSpec) EarlyWakePlan {
	if spec.Kind != LoopUntil && spec.Kind != LoopWhile {
		return EarlyWakePlan{}
	}
	if spec.BodyHasAssignment || len(spec.BodyCommands) != 1 {
		return EarlyWakePlan{}
	}
	body := spec.BodyCommands[0]
	if len(body) < 2 || body[0] != "sleep" {
		return EarlyWakePlan{}
	}
	if spec.ConditionPipeline || len(spec.ConditionArgv) == 0 {
		return EarlyWakePlan{}
	}

	wakeOnTrue := spec.Kind == LoopUntil
	argv := spec.ConditionArgv

	// Normalize `[ ... ]` vs `test ...`
	var testArgs []string
	switch argv[0] {
	case "test":
		testArgs = argv[1:]
	case "[":
		if len(argv) < 2 || argv[len(argv)-1] != "]" {
			return EarlyWakePlan{}
		}
		testArgs = argv[1 : len(argv)-1]
	default:
		// Bare sqlite3, curl, nc, etc. never qualify for early wake.
		return EarlyWakePlan{}
	}

	if len(testArgs) != 2 {
		return EarlyWakePlan{}
	}
	flag, operand := testArgs[0], testArgs[1]

	switch flag {
	case "-e", "-f":
		if operand == "" || len(spec.SubCommandArgv) > 0 {
			return EarlyWakePlan{}
		}
		return EarlyWakePlan{
			Qualifies:      true,
			Trigger:        TriggerFileTest,
			FilePath:       operand,
			WakeOnCondTrue: wakeOnTrue,
		}
	case "-n", "-z":
		if len(spec.SubCommandArgv) < 3 || spec.SubCommandArgv[0] != "sqlite3" {
			return EarlyWakePlan{}
		}
		dbOp, sqlStmt, ok := extractSQLiteDBAndQuery(spec.SubCommandArgv[1:])
		if !ok {
			return EarlyWakePlan{}
		}
		return EarlyWakePlan{
			Qualifies:       true,
			Trigger:         TriggerSQLite,
			DatabaseOperand: dbOp,
			SQL:             sqlStmt,
			ExpectNonEmpty:  flag == "-n",
			WakeOnCondTrue:  wakeOnTrue,
		}
	default:
		return EarlyWakePlan{}
	}
}

func extractSQLiteDBAndQuery(args []string) (dbOp, sqlStmt string, ok bool) {
	var pos []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") && len(pos) == 0 {
			continue
		}
		pos = append(pos, a)
	}
	if len(pos) != 2 {
		return "", "", false
	}
	return pos[0], pos[1], true
}
