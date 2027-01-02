package watchcommand

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// Builtins runs `wait` on queries and handles, and `subscribe`, for one program.
// Each returns the exit status, or an error when it printed no answer.
type Builtins struct {
	// Port is nil where the host watches no queries.
	Port      Port
	Databases DatabaseAddress
	// Untrusted is called before a result that holds data of others is printed.
	Untrusted func(context.Context)
	// Before, when set, refuses a wait on a query or a handle that may not begin now.
	Before func(context.Context) error
}

// HasRecords reports whether a query may name the session's records.
func (b Builtins) HasRecords(ctx context.Context) bool {
	return b.Port != nil && b.Port.HasRecordsDB(ctx)
}

// DatabaseAddress turns the operand of a named database, as a program writes
// it, into the address that a watch keeps.
type DatabaseAddress func(operand string) (string, *toolrejection.ToolReject)

// ProgramDatabases accepts the operands that sqlite3 accepts in this program.
func ProgramDatabases(paths *projectpaths.ProgramPaths) DatabaseAddress {
	return func(operand string) (string, *toolrejection.ToolReject) {
		if paths.ToolContext().Host.Databases == nil {
			return operand, nil
		}
		_, entry, err := projectpaths.DatabaseOperand(paths, operand)
		if err != nil {
			return "", projectpaths.DatabaseRejection(paths, operand, projectpaths.DatabaseRawRead)
		}
		return queryengine.DatabaseAddressPrefix + entry.Name, nil
	}
}

// name replaces the database operands of a query by their addresses.
func (d DatabaseAddress) name(parsed *queryengine.ParsedBuiltin) *toolrejection.ToolReject {
	if parsed.Database == "" {
		parsed.Database = queryengine.RecordsDatabase
	} else {
		address, reject := d(parsed.Database)
		if reject != nil {
			return reject
		}
		parsed.Database = address
	}
	for alias, operand := range parsed.Attached {
		address, reject := d(operand)
		if reject != nil {
			return reject
		}
		parsed.Attached[alias] = address
	}
	return nil
}

// Wait blocks until the watched query or subscription that parsed names has
// something to tell, or for limit when that is positive.
func (b Builtins) Wait(ctx context.Context, parsed queryengine.ParsedBuiltin, wait *commandprogram.ExecutionWait, limit time.Duration, streams commandprogram.Streams) (int, error) {
	if b.Port == nil {
		return 0, unavailable("wait")
	}
	if b.Before != nil && !parsed.Preview {
		ctx = withBeforeBlock(ctx, b.Before)
	}
	if parsed.Kind == queryengine.BuiltinHandleWait {
		res, err := b.Port.WaitHandle(ctx, parsed.Handle, wait, limit, tellUnknown(streams))
		return b.tell(ctx, res, err, wait, limit, streams)
	}
	if reject := b.Databases.name(&parsed); reject != nil {
		return 0, reject
	}
	if parsed.Preview {
		return 0, b.preview(ctx, "wait", parsed, streams)
	}
	res, refusal, err := b.Port.WaitQuery(ctx, parsed, wait, limit, tellUnknown(streams))
	if err := Refused(ctx, "wait", refusal, err); err != nil {
		return 0, err
	}
	return b.tell(ctx, res, nil, wait, limit, streams)
}

func (b Builtins) tell(ctx context.Context, res WaitResult, err error, wait *commandprogram.ExecutionWait, limit time.Duration, streams commandprogram.Streams) (int, error) {
	if err != nil {
		return 0, err
	}
	if res.Capped {
		return Capped(streams, limit), nil
	}
	if res.Envelope != nil && res.Envelope.Untrusted && b.Untrusted != nil {
		b.Untrusted(ctx)
	}
	return res.Status, res.print(ctx, wait.JobHandle(), orDiscard(streams.Output))
}

// Capped ends a wait at the session's limit, and says so beside the output.
func Capped(streams commandprogram.Streams, limit time.Duration) int {
	_, _ = fmt.Fprintf(orDiscard(streams.Error), "{\"ended\":\"session_wait_limit\",\"limit\":%q}\n", limit)
	return 124
}

func (b Builtins) preview(ctx context.Context, cmd string, parsed queryengine.ParsedBuiltin, streams commandprogram.Streams) error {
	preview, err := b.Port.Preview(ctx, parsed)
	if err := Refused(ctx, cmd, preview.Refusal, err); err != nil {
		return err
	}
	text, err := literaljson.Marshal(preview)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(orDiscard(streams.Output), "%s\n", text)
	return err
}

// Subscribe starts, previews or controls a subscription. form is the written form
// of the command.
func (b Builtins) Subscribe(ctx context.Context, form string, request commandprogram.OperationRequest, streams commandprogram.Streams) error {
	if b.Port == nil {
		return unavailable("subscribe")
	}
	parsed, err := queryengine.ParseSubscribeArgs(request.Argv.Values()[1:])
	if err != nil {
		return Usage("subscribe", form, err)
	}
	if parsed.Kind == queryengine.BuiltinSubscribeCtl {
		res, err := b.Port.SubscribeControl(ctx, parsed)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(orDiscard(streams.Output), "%s %s\n", res.Handle, res.State)
		return err
	}
	if reject := b.Databases.name(&parsed); reject != nil {
		return reject
	}
	if parsed.Preview {
		return b.preview(ctx, "subscribe", parsed, streams)
	}
	res, refusal, err := b.Port.Subscribe(ctx, request.Invocation.Identity.ExecutionID, parsed)
	if err := Refused(ctx, "subscribe", refusal, err); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(orDiscard(streams.Output), "%s\n%s\n", res.Handle, res.WaitCommand); err != nil {
		return err
	}
	if res.Undecided != nil {
		tellUnknown(streams)(*res.Undecided)
	}
	return nil
}

// tellUnknown writes that a query has no answer yet, and why, beside the
// command's output.
func tellUnknown(streams commandprogram.Streams) Unknown {
	return func(undecided queryengine.Undecided) {
		line, err := literaljson.Marshal(struct {
			Answer string `json:"answer"`
			queryengine.Undecided
		}{"unknown", undecided})
		if err == nil {
			_, _ = fmt.Fprintf(orDiscard(streams.Error), "%s\n", line)
		}
	}
}

// Refused returns the rejection of a query that cannot be watched, or that the
// host failed to answer. Nothing is watched then, and a program that failed
// without a word would not say so. It returns nil when there is neither.
func Refused(ctx context.Context, cmd string, refusal *sqlshape.Refusal, err error) error {
	if refusal == nil && err == nil {
		return nil
	}
	if refusal == nil {
		if toolrejection.AsToolReject(err) != nil || ctx.Err() != nil {
			return err
		}
		slog.WarnContext(ctx, "watch query failed", "command", cmd, "error", err)
		refusal = &sqlshape.Refusal{Reason: sqlshape.RefusalRecordsUnavailable}
	}
	return refusalRejection(cmd, refusal)
}

func unavailable(cmd string) error {
	return queryRejection(QueryWatchesUnavailable, map[string]any{"command": cmd})
}

// Usage rejects arguments that do not fit form, the written form of cmd.
func Usage(cmd, form string, err error) error {
	if wrong, ok := errors.AsType[*queryengine.UsageError](err); ok && wrong.Word != "" {
		return projectpaths.RefuseOperandEarly(cmd, form, wrong.Word, wrong.Expected)
	}
	return projectpaths.RefuseArguments(cmd, form)
}

func queryRejection(reason QueryRefusal, data map[string]any) error {
	data["reason"] = string(reason)
	code := policycode.WatchQueryUnwatchable
	if slices.Contains(QueryRefusalNoAnswerValues(), reason) {
		// A query without a first answer may well be one that can be watched.
		code = policycode.WatchQueryEvaluationFailed
	}
	return toolrejection.RejectInvalidArguments(code, data)
}

// notWatchable says why no query of a relation can be watched.
var notWatchable = map[sqlshape.NonWatchableReason]QueryRefusal{
	sqlshape.NonWatchableHistory:       QueryRelationHistory,
	sqlshape.NonWatchableFeedsDelivery: QueryRelationFeedsDelivery,
	sqlshape.NonWatchableHostOperation: QueryRelationHostOperation,
	sqlshape.NonWatchableWithheld:      QueryRelationWithheld,
	sqlshape.NonWatchableUndeclared:    QueryRelationUndeclared,
}

// queryRefusal names the reason that the policies explain. A reason that only a
// watch already running can have, or a relation that no catalog holds, is other.
func queryRefusal(ref *sqlshape.Refusal) QueryRefusal {
	reason := QueryRefusal(ref.Reason)
	switch ref.Reason {
	case sqlshape.RefusalRelationNotWatchable:
		reason = notWatchable[ref.CatalogReason]
	case sqlshape.RefusalTimeShape:
		if ref.Relation == string(recordrelations.Calendar) {
			reason = QueryCalendarShape
		}
	}
	if !slices.Contains(AllQueryRefusalValues(), reason) {
		return QueryOther
	}
	return reason
}

// refusalRejection rejects cmd with the facts that the words of its reason name.
func refusalRejection(cmd string, ref *sqlshape.Refusal) error {
	reason, data := queryRefusal(ref), map[string]any{"command": cmd}
	for fact, value := range map[string]string{
		"watch_relation": ref.Relation, "watch_column": ref.Column, "watch_function": ref.Function, "watch_kind": ref.Kind,
		"watch_limit": ref.Limit, "watch_sql_error": ref.SQLError, "watch_until": ref.Until,
	} {
		if value != "" {
			data[fact] = value
		}
	}
	if reason == QueryParameters {
		data["watch_parameters_needed"], data["watch_parameters_given"] = ref.ExpectedParams, ref.GotParams
	}
	if reason == QueryCalendarShape {
		data["watch_times_limit"] = sqlshape.MaxGeneratedTimes
	}
	if reason == QuerySinceUnsupported {
		options := make([]string, len(ref.SinceOptions))
		for i, option := range ref.SinceOptions {
			options[i] = string(option)
		}
		data["watch_since_options"] = options
	}
	return queryRejection(reason, data)
}

func orDiscard(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}
	return w
}
