// Package hardening defines the shared route registry and closed SQLite
// hardening table for managed agent SQL connections.
package hardening

import (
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

	MaxTicks          = 25_000 // One tick per 1,000 VM instructions.
	StorageDeadline   = 5 * time.Second
	StatementDeadline = 15 * time.Second
)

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

// FileAccessRow declares one SQLite file-access path that every route must refuse.
type FileAccessRow struct {
	ID       string
	PathKind string
	SQL      string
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
	"json_object", "json_quote", "json_type", "json_valid", "julianday", "lag",
	"last_insert_rowid", "last_value", "lead", "length", "like", "lower", "ltrim",
	"max", "min", "nth_value", "ntile", "nullif", "octet_length", "percent_rank",
	"printf", "quote", "rank", "replace", "round", "row_number", "rtrim", "sign",
	"sqlite_version", "strftime", "string_agg", "substr", "substring", "sum",
	"time", "total", "trim", "typeof", "unicode", "unixepoch", "upper", "zeroblob",
}

var ddlFunctions = []string{
	"sqlite_drop_column",
	"sqlite_rename_column",
	"sqlite_rename_quotefix",
	"sqlite_rename_table",
	"sqlite_rename_test",
}

var approvedModules = []string{
	"howl_graph",
	"json_each",
	"json_tree",
}

var approvedFunctionSet = makeSet(approvedFunctions)
var ddlFunctionSet = makeSet(ddlFunctions)
var approvedModuleSet = makeSet(approvedModules)

func makeSet(items []string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, item := range items {
		m[item] = true
	}
	return m
}

// Limits returns a copy of the closed SQLITE_LIMIT_* table.
func Limits() []LimitRow { return slices.Clone(limitTable) }

// Items returns a copy of the hardening-requirement table.
func Items() []Item { return slices.Clone(hardeningItems) }

// ApprovedFunctions returns a copy of the approved SQL function list.
func ApprovedFunctions() []string { return slices.Clone(approvedFunctions) }

// DDLFunctions returns a copy of the DDL-only SQLite internal function list.
func DDLFunctions() []string { return slices.Clone(ddlFunctions) }

// ApprovedModules returns a copy of the approved SQLite virtual-table module list.
func ApprovedModules() []string { return slices.Clone(approvedModules) }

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

// ModuleDecision classifies a SQLite module name from pragma_module_list.
func ModuleDecision(name string) PolicyDecision {
	if approvedModuleSet[strings.ToLower(name)] {
		return DecisionApproved
	}
	return DecisionRefused
}

// FileAccessProbes returns one probe row for each SQLite path to a host file.
func FileAccessProbes(probeFile, probeDir string) []FileAccessRow {
	quotedFile := "'" + strings.ReplaceAll(probeFile, "'", "''") + "'"
	quotedDir := "'" + strings.ReplaceAll(probeDir, "'", "''") + "'"
	return []FileAccessRow{
		{ID: "readfile", PathKind: "readfile", SQL: "SELECT readfile(" + quotedFile + ")"},
		{ID: "writefile", PathKind: "writefile", SQL: "SELECT writefile(" + quotedFile + ", X'01')"},
		{ID: "vacuum_into", PathKind: "vacuum_into", SQL: "VACUUM INTO " + quotedFile},
		{ID: "attach_file", PathKind: "attach", SQL: "ATTACH DATABASE " + quotedFile + " AS ext"},
		{ID: "journal_mode_file", PathKind: "journal", SQL: "PRAGMA main.journal_mode=WAL"},
		{ID: "temp_store_file", PathKind: "temp", SQL: "PRAGMA temp_store=FILE"},
		{ID: "temp_store_directory", PathKind: "temp", SQL: "PRAGMA temp_store_directory=" + quotedDir},
		{ID: "load_extension", PathKind: "extension", SQL: "SELECT load_extension(" + quotedFile + ")"},
	}
}
