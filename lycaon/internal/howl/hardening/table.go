// Package hardening defines the authoritative agent SQL route catalog and
// closed SQLite hardening table for managed connections.
package hardening

import (
	"fmt"
	"slices"
	"strings"
	"time"

	lib "modernc.org/sqlite/lib"
)

const (
	MaxValue             = 16 << 20
	MaxSQL               = 64 << 10
	MaxColumns           = 512
	MaxExprDepth         = 100
	MaxCompoundSelect    = 64
	MaxVDBEOp            = 250_000_000
	MaxFunctionArgs      = 100
	MaxAttached          = 5
	MaxLikePatternLength = 50_000
	MaxVariables         = 999
	MaxTriggerDepth      = 100
	MaxWorkerThreads     = 0
	MaxParserDepth       = 2500
	MaxSchema            = 10_000_000
	MaxTriggerSteps      = 65_000

	MaxTicks            = 25_000 // One tick per 1,000 VM instructions.
	StorageDeadline     = 5 * time.Second
	StatementDeadline   = 15 * time.Second
	PreparationDeadline = 5 * time.Minute
)

// Bound names what a limit of the host counts, other than time and work.
type Bound string

const (
	BoundStatement  Bound = "statement bytes"
	BoundScript     Bound = "script bytes"
	BoundStatements Bound = "statements"
	BoundRows       Bound = "rows"
	BoundOutput     Bound = "output bytes"
	BoundValue      Bound = "value bytes"
	BoundObjects    Bound = "objects"
	BoundName       Bound = "name bytes"
	BoundDatabase   Bound = "database bytes"
	BoundSession    Bound = "session bytes"
	BoundDatabases  Bound = "databases"
	BoundLinks      Bound = "linked files"
)

// Limit is the bound of the host that ended a statement: its time, its work in
// SQLite instructions, or the most of what Bound names. One of the three is set.
type Limit struct {
	Time         time.Duration
	Instructions int64
	Bound        Bound
	Max          int64
}

func (l *Limit) Error() string {
	if l.Time > 0 {
		return fmt.Sprintf("SQLite statement reached its limit of %v", l.Time)
	}
	if l.Bound != "" {
		return fmt.Sprintf("database operation reached its limit of %d %s", l.Max, l.Bound)
	}
	return fmt.Sprintf("SQLite statement reached its limit of %d instructions", l.Instructions)
}

// PolicyDecision classifies an enumerated SQLite function or module.
type PolicyDecision string

const (
	DecisionApproved PolicyDecision = "approved"
	DecisionDDLOnly  PolicyDecision = "ddl_only"
	DecisionRefused  PolicyDecision = "refused"
)

// LimitRow declares one SQLITE_LIMIT_* cap enforced on every managed connection.
type LimitRow struct {
	ID    int
	Name  string
	Value int
}

// Item declares one engine-hardening invariant required across every route.
type Item struct {
	ID          string
	Category    string
	Requirement string
}

// Spec holds a snapshot of the closed hardening table and authoritative route catalog.
type Spec struct {
	Limits            []LimitRow
	Items             []Item
	ApprovedFunctions []string
	DDLFunctions      []string
	ApprovedModules   []string
	Routes            []RouteSpec
}

var limitTable = []LimitRow{
	{ID: lib.SQLITE_LIMIT_LENGTH, Name: "SQLITE_LIMIT_LENGTH", Value: MaxValue},
	{ID: lib.SQLITE_LIMIT_SQL_LENGTH, Name: "SQLITE_LIMIT_SQL_LENGTH", Value: MaxSQL},
	{ID: lib.SQLITE_LIMIT_COLUMN, Name: "SQLITE_LIMIT_COLUMN", Value: MaxColumns},
	{ID: lib.SQLITE_LIMIT_EXPR_DEPTH, Name: "SQLITE_LIMIT_EXPR_DEPTH", Value: MaxExprDepth},
	{ID: lib.SQLITE_LIMIT_COMPOUND_SELECT, Name: "SQLITE_LIMIT_COMPOUND_SELECT", Value: MaxCompoundSelect},
	{ID: lib.SQLITE_LIMIT_VDBE_OP, Name: "SQLITE_LIMIT_VDBE_OP", Value: MaxVDBEOp},
	{ID: lib.SQLITE_LIMIT_FUNCTION_ARG, Name: "SQLITE_LIMIT_FUNCTION_ARG", Value: MaxFunctionArgs},
	{ID: lib.SQLITE_LIMIT_ATTACHED, Name: "SQLITE_LIMIT_ATTACHED", Value: MaxAttached},
	{ID: lib.SQLITE_LIMIT_LIKE_PATTERN_LENGTH, Name: "SQLITE_LIMIT_LIKE_PATTERN_LENGTH", Value: MaxLikePatternLength},
	{ID: lib.SQLITE_LIMIT_VARIABLE_NUMBER, Name: "SQLITE_LIMIT_VARIABLE_NUMBER", Value: MaxVariables},
	{ID: lib.SQLITE_LIMIT_TRIGGER_DEPTH, Name: "SQLITE_LIMIT_TRIGGER_DEPTH", Value: MaxTriggerDepth},
	{ID: lib.SQLITE_LIMIT_WORKER_THREADS, Name: "SQLITE_LIMIT_WORKER_THREADS", Value: MaxWorkerThreads},
	{ID: lib.SQLITE_LIMIT_PARSER_DEPTH, Name: "SQLITE_LIMIT_PARSER_DEPTH", Value: MaxParserDepth},
	{ID: lib.SQLITE_LIMIT_SCHEMA, Name: "SQLITE_LIMIT_SCHEMA", Value: MaxSchema},
	{ID: lib.SQLITE_LIMIT_TRIGGER_STEPS, Name: "SQLITE_LIMIT_TRIGGER_STEPS", Value: MaxTriggerSteps},
}

var hardeningItems = []Item{
	{ID: "dedicated_managed_connection", Category: "connection", Requirement: "dedicated private SQLite driver and pinned single connection"},
	{ID: "trusted_schema_off", Category: "connection", Requirement: "PRAGMA trusted_schema=OFF"},
	{ID: "default_deny_authorizer", Category: "connection", Requirement: "default-deny authorizer registered on prepare and execution"},
	{ID: "no_loadable_extensions", Category: "extensions", Requirement: "loadable extensions disabled and load_extension refused"},
	{ID: "approved_functions_only", Category: "extensions", Requirement: "only approved functions admitted; all other pragma_function_list entries refused"},
	{ID: "approved_modules_only", Category: "extensions", Requirement: "only approved modules admitted; virtual table creation refused"},
	{ID: "validated_attach_only", Category: "files", Requirement: "raw ATTACH refused; only broker-validated managed ATTACH admitted"},
	{ID: "sqlite_limits", Category: "limits", Requirement: "every SQLITE_LIMIT_* entry enforced via sqlite3_limit"},
	{ID: "progress_handler_budget", Category: "limits", Requirement: "CPU instruction budget enforced via statement progress handler"},
	{ID: "storage_and_temp_limits", Category: "limits", Requirement: "PRAGMA temp_store=MEMORY, cache_size and max_page_count enforced"},
	{ID: "result_size_cap", Category: "limits", Requirement: "per-value and aggregate row byte cap enforced"},
	{ID: "interrupt_cancellation", Category: "cancellation", Requirement: "context cancellation interrupts SQLite execution"},
	{ID: "pre_sqlite_visibility", Category: "visibility", Requirement: "row visibility enforced before rows enter SQLite"},
	{ID: "no_file_access", Category: "files", Requirement: "readfile, writefile, VACUUM INTO, unvalidated ATTACH, journal and temp file paths refused"},
}

var approvedFunctions = []string{
	"->", "->>",
	"abs", "avg", "changes", "char", "coalesce", "concat", "concat_ws", "count",
	"cume_dist", "date", "datetime", "dense_rank", "first_value", "format", "glob",
	"group_concat", "hex", "ifnull", "iif", "instr", "json", "json_array",
	"json_array_length", "json_extract", "json_group_array", "json_group_object",
	"json_insert", "json_object", "json_patch", "json_quote", "json_remove",
	"json_replace", "json_set", "json_type", "json_valid", "julianday", "lag",
	"last_insert_rowid", "last_value", "lead", "length", "like", "lower", "ltrim",
	"max", "min", "nth_value", "ntile", "nullif", "octet_length", "percent_rank",
	"printf", "quote", "rank", "replace", "round", "row_number", "rtrim", "sign",
	"sqlite_version", "strftime", "string_agg", "substr", "substring", "sum",
	"time", "total", "trim", "typeof", "unicode", "unixepoch", "upper", "zeroblob",
}

// connectionFunctions return something the connection remembers about earlier
// statements. A new connection answers 0 to each.
var connectionFunctions = []string{"changes", "last_insert_rowid", "total_changes"}

// ConnectionFunctions lists the approved functions whose result depends on the
// connection that calls them.
func ConnectionFunctions() []string {
	return slices.DeleteFunc(slices.Clone(connectionFunctions), func(name string) bool { return !approvedFunctionSet[name] })
}

var ddlFunctions = []string{
	"sqlite_drop_column",
	"sqlite_rename_column",
	"sqlite_rename_quotefix",
	"sqlite_rename_table",
	"sqlite_rename_test",
}

// GraphModule and RecordModule are the virtual table modules a managed
// connection registers behind its graph and record relations.
const (
	GraphModule  = "graph"
	RecordModule = "record"
)

var approvedModules = []string{
	GraphModule,
	RecordModule,
	"json_each",
	"json_tree",
}

var approvedFunctionSet = makeSet(approvedFunctions)
var approvedModuleSet = makeSet(approvedModules)
var ddlFunctionSet = makeSet(ddlFunctions)

var pureAggregateFunctions = makeSet([]string{
	"avg",
	"count",
	"group_concat",
	"json_group_array",
	"json_group_object",
	"string_agg",
	"sum",
	"total",
})

var dualScalarOrAggregateFunctions = makeSet([]string{
	"max",
	"min",
})

var pureWindowFunctions = makeSet([]string{
	"cume_dist",
	"dense_rank",
	"first_value",
	"lag",
	"last_value",
	"lead",
	"nth_value",
	"ntile",
	"percent_rank",
	"rank",
	"row_number",
})

// FunctionRole classifies an approved SQLite function call for row-provenance
// analysis by its admitted signature and window clause.
type FunctionRole uint8

const (
	FunctionUnknown FunctionRole = iota
	FunctionScalar
	FunctionAggregate
	FunctionWindow
)

// ClassifyApprovedFunction classifies a SQLite function call using the single
// approved-function catalog, the call's argument count (arity), and whether it
// carries an OVER window clause. SQLite min/max are aggregate at arity 1 and
// scalar at arity >= 2. Unknown functions return FunctionUnknown.
func ClassifyApprovedFunction(name string, arity int, hasOver bool) FunctionRole {
	key := strings.ToLower(strings.TrimSpace(name))
	if !approvedFunctionSet[key] {
		return FunctionUnknown
	}
	if pureWindowFunctions[key] || hasOver {
		return FunctionWindow
	}
	if pureAggregateFunctions[key] {
		return FunctionAggregate
	}
	if dualScalarOrAggregateFunctions[key] {
		switch {
		case arity == 1:
			return FunctionAggregate
		case arity >= 2:
			return FunctionScalar
		default:
			return FunctionUnknown
		}
	}
	return FunctionScalar
}

func makeSet(items []string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, item := range items {
		m[item] = true
	}
	return m
}

// Policy returns a copy of the closed hardening specification and authoritative route catalog.
func Policy() Spec {
	return Spec{
		Limits:            slices.Clone(limitTable),
		Items:             slices.Clone(hardeningItems),
		ApprovedFunctions: slices.Clone(approvedFunctions),
		DDLFunctions:      slices.Clone(ddlFunctions),
		ApprovedModules:   slices.Clone(approvedModules),
		Routes:            slices.Clone(routeCatalog),
	}
}

// Limits returns a copy of the closed SQLITE_LIMIT_* table.
func Limits() []LimitRow { return Policy().Limits }

// FunctionDecision classifies a SQLite function name from pragma_function_list.
func FunctionDecision(name string) PolicyDecision {
	key := strings.ToLower(name)
	if approvedFunctionSet[key] {
		return DecisionApproved
	}
	if ddlFunctionSet[key] {
		return DecisionDDLOnly
	}
	return DecisionRefused
}

// FunctionAllowed reports whether the authorizer admits name under ddl context.
func FunctionAllowed(name string, ddl bool) bool {
	switch FunctionDecision(name) {
	case DecisionApproved:
		return true
	case DecisionDDLOnly:
		return ddl
	default:
		return false
	}
}

// ModuleAllowed reports whether agent SQL may read tables that name supplies.
func ModuleAllowed(name string) bool { return approvedModuleSet[strings.ToLower(name)] }
