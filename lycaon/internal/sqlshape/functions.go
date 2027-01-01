package sqlshape

import "strings"

// FunctionClass classifies a SQLite or host function for subscription observability.
type FunctionClass string

const (
	FuncDeterministic    FunctionClass = "deterministic"
	FuncNondeterministic FunctionClass = "nondeterministic"
	FuncClockDependent   FunctionClass = "clock_dependent"
	FuncTemporal         FunctionClass = "temporal"
)

// FunctionSpec is one entry in the typed watchfunctions catalog.
type FunctionSpec struct {
	Name                  string
	Class                 FunctionClass
	Aggregate             bool
	OrderSensitive        bool
	OrderInsensitiveIfInt bool // sum, avg, total are order-insensitive only when input is proven INTEGER
	Reads                 []string
}

// watchFunctions is the closed catalog of SQLite and host functions for subscriptions.
var watchFunctions = map[string]FunctionSpec{
	// Deterministic scalar functions
	"abs":               {Name: "abs", Class: FuncDeterministic},
	"char":              {Name: "char", Class: FuncDeterministic},
	"coalesce":          {Name: "coalesce", Class: FuncDeterministic},
	"concat":            {Name: "concat", Class: FuncDeterministic},
	"concat_ws":         {Name: "concat_ws", Class: FuncDeterministic},
	"format":            {Name: "format", Class: FuncDeterministic},
	"glob":              {Name: "glob", Class: FuncDeterministic},
	"hex":               {Name: "hex", Class: FuncDeterministic},
	"ifnull":            {Name: "ifnull", Class: FuncDeterministic},
	"iif":               {Name: "iif", Class: FuncDeterministic},
	"instr":             {Name: "instr", Class: FuncDeterministic},
	"length":            {Name: "length", Class: FuncDeterministic},
	"like":              {Name: "like", Class: FuncDeterministic},
	"lower":             {Name: "lower", Class: FuncDeterministic},
	"ltrim":             {Name: "ltrim", Class: FuncDeterministic},
	"max":               {Name: "max", Class: FuncDeterministic, Aggregate: true},
	"min":               {Name: "min", Class: FuncDeterministic, Aggregate: true},
	"nullif":            {Name: "nullif", Class: FuncDeterministic},
	"octet_length":      {Name: "octet_length", Class: FuncDeterministic},
	"printf":            {Name: "printf", Class: FuncDeterministic},
	"quote":             {Name: "quote", Class: FuncDeterministic},
	"replace":           {Name: "replace", Class: FuncDeterministic},
	"round":             {Name: "round", Class: FuncDeterministic},
	"rtrim":             {Name: "rtrim", Class: FuncDeterministic},
	"sign":              {Name: "sign", Class: FuncDeterministic},
	"substr":            {Name: "substr", Class: FuncDeterministic},
	"substring":         {Name: "substring", Class: FuncDeterministic},
	"trim":              {Name: "trim", Class: FuncDeterministic},
	"typeof":            {Name: "typeof", Class: FuncDeterministic},
	"unhex":             {Name: "unhex", Class: FuncDeterministic},
	"unicode":           {Name: "unicode", Class: FuncDeterministic},
	"upper":             {Name: "upper", Class: FuncDeterministic},
	"zeroblob":          {Name: "zeroblob", Class: FuncDeterministic},
	"json":              {Name: "json", Class: FuncDeterministic},
	"json_array":        {Name: "json_array", Class: FuncDeterministic},
	"json_array_length": {Name: "json_array_length", Class: FuncDeterministic},
	"json_extract":      {Name: "json_extract", Class: FuncDeterministic},
	"json_object":       {Name: "json_object", Class: FuncDeterministic},
	"json_type":         {Name: "json_type", Class: FuncDeterministic},
	"json_valid":        {Name: "json_valid", Class: FuncDeterministic},

	// Deterministic aggregates
	"count": {Name: "count", Class: FuncDeterministic, Aggregate: true},

	// Order-sensitive aggregates (unless proven INTEGER for sum/avg/total)
	"sum":               {Name: "sum", Class: FuncDeterministic, Aggregate: true, OrderSensitive: true, OrderInsensitiveIfInt: true},
	"avg":               {Name: "avg", Class: FuncDeterministic, Aggregate: true, OrderSensitive: true, OrderInsensitiveIfInt: true},
	"total":             {Name: "total", Class: FuncDeterministic, Aggregate: true, OrderSensitive: true, OrderInsensitiveIfInt: true},
	"group_concat":      {Name: "group_concat", Class: FuncDeterministic, Aggregate: true, OrderSensitive: true},
	"string_agg":        {Name: "string_agg", Class: FuncDeterministic, Aggregate: true, OrderSensitive: true},
	"json_group_array":  {Name: "json_group_array", Class: FuncDeterministic, Aggregate: true, OrderSensitive: true},
	"json_group_object": {Name: "json_group_object", Class: FuncDeterministic, Aggregate: true, OrderSensitive: true},

	// Window functions. Rows that are equal in the window's order get the same rank,
	// and any order among them otherwise.
	"rank":         {Name: "rank", Class: FuncDeterministic},
	"dense_rank":   {Name: "dense_rank", Class: FuncDeterministic},
	"percent_rank": {Name: "percent_rank", Class: FuncDeterministic},
	"cume_dist":    {Name: "cume_dist", Class: FuncDeterministic},
	"row_number":   {Name: "row_number", Class: FuncDeterministic, OrderSensitive: true},
	"ntile":        {Name: "ntile", Class: FuncDeterministic, OrderSensitive: true},
	"lag":          {Name: "lag", Class: FuncDeterministic, OrderSensitive: true},
	"lead":         {Name: "lead", Class: FuncDeterministic, OrderSensitive: true},
	"first_value":  {Name: "first_value", Class: FuncDeterministic, OrderSensitive: true},
	"last_value":   {Name: "last_value", Class: FuncDeterministic, OrderSensitive: true},
	"nth_value":    {Name: "nth_value", Class: FuncDeterministic, OrderSensitive: true},

	// Nondeterministic functions
	"random":            {Name: "random", Class: FuncNondeterministic},
	"randomblob":        {Name: "randomblob", Class: FuncNondeterministic},
	"changes":           {Name: "changes", Class: FuncNondeterministic},
	"total_changes":     {Name: "total_changes", Class: FuncNondeterministic},
	"last_insert_rowid": {Name: "last_insert_rowid", Class: FuncNondeterministic},
	"likelihood":        {Name: "likelihood", Class: FuncDeterministic},
	"likely":            {Name: "likely", Class: FuncDeterministic},
	"unlikely":          {Name: "unlikely", Class: FuncDeterministic},

	// SQLite reports the keywords of the current time as functions.
	"current_timestamp": {Name: "current_timestamp", Class: FuncClockDependent},
	"current_date":      {Name: "current_date", Class: FuncClockDependent},
	"current_time":      {Name: "current_time", Class: FuncClockDependent},

	// Temporal functions (require affirmative argument proof)
	"date":      {Name: "date", Class: FuncTemporal},
	"time":      {Name: "time", Class: FuncTemporal},
	"datetime":  {Name: "datetime", Class: FuncTemporal},
	"julianday": {Name: "julianday", Class: FuncTemporal},
	"unixepoch": {Name: "unixepoch", Class: FuncTemporal},
	"strftime":  {Name: "strftime", Class: FuncTemporal},
	"timediff":  {Name: "timediff", Class: FuncTemporal},
}

// LookupFunction looks up a SQLite or host function in watchfunctions.
func LookupFunction(name string) (FunctionSpec, bool) {
	spec, ok := watchFunctions[strings.ToLower(strings.TrimSpace(name))]
	return spec, ok
}

// aggregates reports whether the call combines rows. With several arguments max and
// min compare these instead, and over a
// window each row keeps its own result.
func (fn FuncCallExpr) aggregates() bool {
	spec, ok := LookupFunction(fn.Name)
	return ok && spec.Aggregate && fn.Over == nil && (len(fn.Args) < 2 || spec.Name != "max" && spec.Name != "min")
}

// deterministicTemporalModifiers is the closed set of deterministic SQLite
// date/time modifiers. `localtime` and `utc` are excluded because they read
// the host time zone.
var deterministicTemporalModifiers = map[string]bool{
	"start of month": true,
	"start of year":  true,
	"start of day":   true,
	"unixepoch":      true,
	"julianday":      true,
	"auto":           true,
	"subsec":         true,
	"subsecond":      true,
}

func isDeterministicTemporalModifier(mod string) bool {
	m := strings.ToLower(strings.TrimSpace(mod))
	if m == "localtime" || m == "utc" {
		return false
	}
	if deterministicTemporalModifiers[m] {
		return true
	}
	// Fixed numeric offset modifiers: "+/-N days|hours|minutes|seconds|months|years"
	// or "weekday N" or "ceiling"/"floor".
	if m == "ceiling" || m == "floor" {
		return true
	}
	if strings.HasPrefix(m, "weekday ") {
		rest := strings.TrimSpace(strings.TrimPrefix(m, "weekday "))
		return len(rest) == 1 && rest[0] >= '0' && rest[0] <= '6'
	}
	fields := strings.Fields(m)
	if len(fields) == 2 {
		unit := fields[1]
		switch unit {
		case "day", "days", "hour", "hours", "minute", "minutes", "second", "seconds", "month", "months", "year", "years":
			_, err := parseSQLNumberLiteral(fields[0])
			return err == nil
		}
	}
	return false
}

// isCurrentTimeSpelling reports whether s is SQLite's current-time spelling.
func isCurrentTimeSpelling(s string) bool {
	return strings.EqualFold(strings.TrimSpace(s), "now")
}

// isClockKeyword reports whether an identifier token is a SQLite current-time keyword.
func isClockKeyword(ident string) bool {
	switch strings.ToUpper(ident) {
	case "CURRENT_DATE", "CURRENT_TIME", "CURRENT_TIMESTAMP":
		return true
	default:
		return false
	}
}
