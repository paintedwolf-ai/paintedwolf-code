package toolhost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/survey"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
)

type databaseRelease func() error

func (f databaseRelease) Close() error { return f() }

// recordTarget addresses the database that served a record.
type recordTarget struct {
	kind            recordrelations.Database
	operand, rootID string
}

func frameRecordTarget(frame *workspace.Frame, key string) recordTarget {
	entry, operand, ok := frame.Served(key)
	if !ok {
		return recordTarget{}
	}
	return recordTarget{kind: databaseKind(entry), operand: operand, rootID: entry.RootID()}
}

func databaseKind(entry workspace.Entry) recordrelations.Database {
	if entry.Records() {
		return recordrelations.RecordsDatabase
	}
	return recordrelations.RootDatabase
}

// recordDatabaseReads records which records reached stdout and which reads
// earned no credit, each against the database that served it.
func recordDatabaseReads(out *tools.ToolInvocationOut, frame *workspace.Frame, result shell.Result, sink tools.RecordSink, pipe any) {
	for _, pin := range result.RecordPins {
		relName, id, ok := evidence.ParseRecordSourcePin(pin.Source.SourceID)
		if !ok {
			continue
		}
		rel, ok := recordrelations.Lookup(relName)
		if !ok || rel.Evidence.Kind == "" || rel.Evidence.Kind == "none" {
			continue
		}
		target := frameRecordTarget(frame, pin.Root)
		out.AddEmittedRecordPin(tools.EmittedRecordPin{
			SourceID:     pin.Source.SourceID,
			Relation:     relName,
			EvidenceKind: string(rel.Evidence.Kind),
			RecordID:     id,
			Database:     target.operand,
			RootID:       target.rootID,
			Sink:         sink,
			Pipe:         pipe,
		})
	}
	for _, u := range result.UncreditedRecordReads {
		read := tools.UncreditedRecordRead{Relation: u.Relation, EvidenceKind: u.EvidenceKind, Reason: u.Reason}
		if _, ok := recordrelations.Lookup(u.Relation); ok {
			target := frameRecordTarget(frame, u.Root)
			read.Database, read.RootID = target.operand, target.rootID
		}
		out.AddUncreditedRecordRead(read)
	}
}

// OwedEnds lists the finished work whose end a session has not been shown.
type OwedEnds func(ctx context.Context, sessionID string) ([]owedresults.Row, error)

// open returns what the session is owed. What cannot be read stays owed.
func (o OwedEnds) open(ctx context.Context, sessionID string) []owedresults.Row {
	if o == nil || sessionID == "" {
		return nil
	}
	rows, err := o(ctx, sessionID)
	if err != nil {
		slog.WarnContext(ctx, "owed results not read", "session_id", sessionID, "error", err)
		return nil
	}
	return rows
}

// recordShownEnds keeps the ends that were owed before the read. Work that ended
// during it can have been shown while it still ran.
func recordShownEnds(out *tools.ToolInvocationOut, before []owedresults.Row, shown []recordrelations.End, sink tools.RecordSink, pipe any) {
	for _, end := range shown {
		kind := owedresults.Kind(end.Work)
		if !slices.ContainsFunc(before, func(row owedresults.Row) bool { return row.Kind == kind && row.SourceID == end.ID }) {
			continue
		}
		out.WithLock(func(o *tools.ToolInvocationOut) {
			o.RecordDeliveries.Ends = append(o.RecordDeliveries.Ends, tools.EmittedEnd{End: kind.End(end.ID), Sink: sink, Pipe: pipe})
		})
	}
}

// recordUnlistedValues puts each closed column whose compared value left a
// statement without rows on the call's result, for the command and Python.
func recordUnlistedValues(out *tools.ToolInvocationOut, values []shell.UnlistedValue) {
	if out == nil || len(values) == 0 {
		return
	}
	out.WithLock(func(o *tools.ToolInvocationOut) {
		for _, value := range values {
			o.Facts = o.Facts.WithFeedback(policycode.RecordsValueUnknown, map[string]any{
				"database_relation": value.Relation, "database_column": value.Column, "database_allowed_values": value.Allowed,
			}, nil)
		}
	})
}

func selectDatabaseOperationMode(ctx context.Context, boundary *sandbox.Boundary, root *projectpaths.ProgramPaths, args commandprogram.Fields) (string, bool) {
	spec, ok, err := commandprogram.ResolveCommand(args)
	if err != nil || !ok {
		return "", false
	}
	bound, err := (commandprogram.CatalogBinder{}).Bind(spec, args)
	if err != nil || len(bound.Operands()) == 0 {
		return "", false
	}
	_, entry, err := projectpaths.DatabaseOperand(root, bound.Operands()[0].Value)
	if err != nil {
		if errors.Is(err, shell.ErrUnknownName) {
			return "query", true
		}
		return "", false
	}
	tc := root.ToolContext()
	effects, err := boundary.CommandEffects(ctx, tc.ProfileID())
	if err != nil {
		return "", false
	}
	mutation, _ := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	reach, ok := boundary.ProfileRecordsReach(ctx, tc.Identity.SessionID, tc.ProfileID(), recordrelations.Topology{})
	if !ok {
		return "", false
	}
	recordsScoped := reach.CommandScope == recordrelations.CommandScopeRecords
	return commandmode.SelectModeUnder(spec, bound, entry.Records() || recordsScoped || tc.Source.AskMode || tc.Source.ReadOnly || !effects.Allows(mutation))
}

// statementsWrittenOut reports whether the command itself contains the SQL that
// sqlite3 runs, as arguments or as a here-document without an expansion. Text
// from a pipe, a file, a variable or another command's arguments is not in it.
func statementsWrittenOut(statement commandsurface.Statement, statements []string) bool {
	if len(statements) == 0 {
		var input []commandsurface.ProgramRedirect
		for _, r := range statement.Redirects {
			if strings.HasPrefix(r.Operator, "<") {
				input = append(input, r)
			}
		}
		if len(input) != 1 || input[0].HereDocument == nil {
			return false
		}
		_, static := commandsurface.StaticWordText(*input[0].HereDocument)
		return static
	}
	call, ok := statement.Command.(commandsurface.SimpleCommand)
	if !ok || len(call.Words) <= len(statements) {
		return false
	}
	for i, word := range call.Words[len(call.Words)-len(statements):] {
		if text, static, fixed := commandsurface.WrittenWord(word); !static || !fixed || text != statements[i] {
			return false
		}
	}
	return true
}

func databaseOperation(boundary *sandbox.Boundary, catalog *sourcecatalog.Catalog, memory *toolcontract.ProgramMemory, root *projectpaths.ProgramPaths, copyState *shell.CopyState, records func() *shell.RecordRequests, owed OwedEnds) command.NativeOperation {
	return command.NativeOperation{Tool: "sqlite3", SelectMode: func(ctx context.Context, args commandprogram.Fields) (string, bool) {
		return selectDatabaseOperationMode(ctx, boundary, root, args)
	}, Prepare: func(ctx context.Context, paths *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
		// Rules, cards and detection see references; only the shell gets the marks.
		request = request.Public()
		args := request.Argv.Values()[1:]
		opts, err := shell.Parse(args)
		if err != nil {
			return command.NativePrepared{}, projectpaths.DatabaseStop(shell.Unsupported, err, shell.Result{})
		}
		path, entry, err := projectpaths.DatabaseOperand(paths, opts.Operand)
		if err != nil {
			// An operand that names no database in this view says nothing
			// about any bound database.
			kind := shell.Kind(err)
			stop := projectpaths.DatabaseStop(kind, err, shell.Result{})
			if kind == shell.UnknownName {
				stop.DatabaseRecovery = projectpaths.DatabaseRecovery(paths.ToolContext(), boundary, nil, "")
				if opts.ReadOnly && !projectpaths.DatabaseAddress(paths, opts.Operand) {
					stop.Data["database_file_not_found"] = true
					stop.Data["path"] = opts.Operand
				}
			}
			return command.NativePrepared{}, stop
		}
		frame := paths.ToolContext().Host.Databases
		spec, _, err := commandprogram.ResolveCommand(request.Argv)
		if err != nil {
			return command.NativePrepared{}, err
		}
		bound, err := (commandprogram.CatalogBinder{}).Bind(spec, request.Argv)
		if err != nil {
			return command.NativePrepared{}, err
		}
		scope := command.DatabaseScopeFor(dispatch, request)
		recordsScoped := false
		if tc := paths.ToolContext(); boundary != nil {
			reach, ok := boundary.ProfileRecordsReach(ctx, tc.Identity.SessionID, tc.ProfileID(), recordrelations.Topology{})
			if !ok {
				return command.NativePrepared{}, recordaccess.ErrUnavailable
			}
			recordsScoped = reach.CommandScope == recordrelations.CommandScopeRecords
		}
		mode, known := commandmode.SelectModeUnder(spec, bound, entry.Records() || recordsScoped || !scope.Writable)
		if !known {
			return command.NativePrepared{}, workspace.ErrUnavailable
		}
		writtenOut := statementsWrittenOut(request.Statement, opts.Statements)
		args[len(args)-len(opts.Statements)-1] = path
		marked := request.WithMarks().Argv.Values()
		copy(args[len(args)-len(opts.Statements):], marked[len(marked)-len(opts.Statements):])
		check := func(ctx context.Context) error {
			return frame.Guard(ctx, []string{entry.Key}, func() error { return nil })
		}
		// Only a resolved, argv-supplied batch gets local detection reach.
		// Stdin is deferred at policy evaluation.
		var proof toolcontract.DatabaseBatch
		if len(opts.Statements) > 0 {
			if err := check(ctx); err != nil {
				return command.NativePrepared{}, projectpaths.DatabaseStop(shell.Kind(err), err, shell.Result{})
			}
			proof = toolcontract.BoundDatabaseBatch(request.Invocation.Identity.ExecutionID, request.Argv.Values())
		}
		review := bound.Review("sqlite3")
		review.Record = map[string]any{toolcontract.DatabaseArgument: string(databaseKind(entry))}
		return command.NativePrepared{DatabaseBatch: proof, Mode: mode, PlacesSecrets: true, Review: review, CheckAdmission: check,
			Invoke: func(ctx context.Context, tc tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
				fail := func(cause *toolrejection.ToolReject) (toolcontract.ProducerResult, error) {
					return toolcontract.ProducerResult{Terminal: toolcontract.ProducerRefused, Status: 2, EffectCertainty: toolcontract.EffectNone, StopCode: cause.Code}, cause
				}
				if tc.Host.Databases == nil || tc.Host.Databases.Namespace() != frame.Namespace() {
					return fail(projectpaths.DatabaseStop(shell.Stale, workspace.ErrStale, shell.Result{}))
				}
				if err := check(ctx); err != nil {
					return fail(projectpaths.DatabaseStop(shell.Kind(err), err, shell.Result{}))
				}
				budget := projectpaths.DatabaseBudget{Memory: memory}
				parser := sourceparse.New()
				execution := request.Invocation.Identity.ExecutionID
				allow := mode == "session" && !recordsScoped && !tc.Source.ReadOnly && !tc.Source.AskMode
				broker, err := databaseBroker(ctx, tc, boundary, catalog, memory, frame, parser, budget, execution, allow)
				if err != nil {
					return fail(projectpaths.DatabaseStop(shell.Kind(err), err, shell.Result{}))
				}
				output := &databaseOutput{sink: streams.Output}
				requests := records()
				if commandprogram.InBackgroundJob(ctx) {
					requests = requests.In(recordrelations.WriteContextBackgroundJob)
				}
				in := shell.Invocation{Args: args, Stdin: streams.Input, Stdout: output, Stderr: io.Discard, Broker: broker, Budget: budget, OperationID: execution, CopyState: copyState, WrittenOut: writtenOut, Records: requests, Secrets: request.Marks}
				before := owed.open(ctx, tc.Identity.SessionID)
				result, err := shell.Run(ctx, in)
				if result.Untrusted {
					command.MarkUntrustedOutput(ctx)
				}
				sink, pipe := tools.RecordSinkFromContext(ctx)
				recordDatabaseReads(tc.Effects.Out, frame, result, sink, pipe)
				recordShownEnds(tc.Effects.Out, before, result.ShownEnds, sink, pipe)
				outcome := toolcontract.ProducerResult{Status: result.Status, Terminal: toolcontract.ProducerCompleted, Complete: !result.Partial() && err == nil, PublicationEligible: result.Status == 0 && err == nil && !result.Partial(), EffectCertainty: toolcontract.EffectNone, DatabaseReads: result.Reads()}
				outcome.DecidesTurn = slices.ContainsFunc(result.Records, func(r recordcommits.Record) bool { return r.TurnRow() != nil })
				outcome.Bookkeeping = result.OnlyChangedRecords()
				if n := len(result.Commits); n != 0 {
					receipt := result.Commits[n-1]
					outcome.Evidence = toolcontract.OperationEvidence{Owner: spec.Owner, OwnerRef: execution, Kind: "session-database", EvidenceRef: fmt.Sprintf("%s/%d/%d", receipt.OperationID, receipt.Ordinal, receipt.Generation)}
				}
				if result.Confirmed() != 0 {
					outcome.EffectCertainty = toolcontract.EffectCompleted
				}
				// The kind already orders what ended the statement: a caller
				// that left hides neither an unknown commit nor a limit.
				reason := shell.Kind(err)
				if reason == shell.Uncertain {
					outcome.EffectCertainty = toolcontract.EffectUnknown
				}
				if ctx.Err() != nil && (err == nil || reason == shell.Interrupted) {
					outcome.Terminal = toolcontract.ProducerInterrupted
					outcome.Status = 130
					outcome.PublicationEligible = false
					return outcome, ctx.Err()
				}
				if err != nil {
					if witness := output.closure(err); witness != nil && !result.Partial() && outcome.EffectCertainty != toolcontract.EffectUnknown {
						outcome.Terminal = toolcontract.ProducerFailed
						outcome.Status = 1
						return outcome, witness
					}
					cause := databaseStopForError(tc, boundary, frame, &entry, reason, err, result, scope.Standalone)
					outcome.Terminal = toolcontract.ProducerRefused
					if result.Ran || outcome.EffectCertainty != toolcontract.EffectNone {
						outcome.Terminal = toolcontract.ProducerFailed
					}
					outcome.StopCode = cause.Code
					return outcome, cause
				}
				if result.Partial() {
					meaning, renderErr := incompleteMeaning(ctx, result)
					if renderErr != nil {
						return outcome, renderErr
					}
					// Do not relay diagnostic text from saved or revoked inputs.
					_, err = fmt.Fprintf(streams.Error, "sqlite3: status=3 incomplete_evidence=%t truncated_output=%t%s%s\n%s\n", result.IncompleteEvidence, result.OutputTruncated, shell.EvidenceNote(result.UnresolvedCalls, result.LimitedFiles), incompleteReasons(result), meaning)
				}
				noteLimitedFiles(tc.Effects.DatabaseLimits, result)
				recordUnlistedValues(tc.Effects.Out, result.UnlistedValues)
				return outcome, err
			}}, nil
	}}
}

// databaseStopForError builds the single structured refusal for a database
// error and attaches live recovery when safe, shared by sqlite3 and Python.
func databaseStopForError(
	tc tools.ToolContext,
	boundary *sandbox.Boundary,
	frame *workspace.Frame,
	opened *workspace.Entry,
	reason shell.ErrorKind,
	err error,
	result shell.Result,
	standalone bool,
) *toolrejection.ToolReject {
	if reject := toolrejection.AsToolReject(err); reject != nil {
		return reject
	}
	cause := projectpaths.DatabaseStop(reason, err, result)
	if reason == shell.UnknownName {
		cause.DatabaseRecovery = projectpaths.DatabaseRecovery(tc, boundary, nil, "")
		return cause
	}
	// Recovery is attached only where it cannot replay or extend an
	// earlier committed write: either the stop kind's recovery is safe
	// after commits, or the invocation is standalone, complete, and has
	// no commits.
	fault, hasFault := shell.SQLFault(err)
	if hasFault && fault.HeldBy == recordrelations.RootDatabase {
		cause.DatabaseRecovery = projectpaths.DatabaseRecovery(tc, boundary, nil, "")
	} else if relation, ok := shell.RecoveryTarget(reason, err); ok && (reason.IsRecoverySafe() || (hasFault && fault.HeldBy == recordrelations.RecordsDatabase) || (standalone && !result.Partial() && result.Confirmed() == 0)) {
		if targetEntry, known := recoveryEntryForError(frame, opened, err); known {
			cause.DatabaseRecovery = projectpaths.DatabaseRecovery(tc, boundary, targetEntry, relation)
		}
	}
	return cause
}

// recoveryEntryForError resolves the database entry that actually failed. When
// err names a failed record database, that database is looked up in frame; if
// it is not known, recovery offers no command.
func recoveryEntryForError(frame *workspace.Frame, opened *workspace.Entry, err error) (*workspace.Entry, bool) {
	target, hasTarget := shell.RecoveryDatabase(err)
	if !hasTarget {
		return opened, true
	}
	if frame == nil {
		return nil, false
	}
	if target.Records {
		rec, lookupErr := frame.Lookup(workspace.RecordsName)
		if lookupErr != nil {
			return nil, false
		}
		return &rec, true
	}
	if target.RootID != "" {
		for _, candidate := range frame.Entries() {
			if candidate.Key == target.RootID || candidate.RootID() == target.RootID {
				matched := candidate
				return &matched, true
			}
		}
	}
	return nil, false
}

// NewReadOnlyDatabaseBroker gives a watch the databases of a managed command.
func NewReadOnlyDatabaseBroker(
	parent context.Context,
	tc tools.ToolContext,
	boundary *sandbox.Boundary,
	catalog *sourcecatalog.Catalog,
	memory *toolcontract.ProgramMemory,
	frame *workspace.Frame,
	parser *sourceparse.Parser,
	budget relation.Budget,
	execution string,
) (shell.Broker, error) {
	return databaseBroker(parent, tc, boundary, catalog, memory, frame, parser, budget, execution, false)
}

// incompleteMeaning renders the pack's explanation of the typed status 3
// fields. Diagnostic text from saved or revoked inputs is never relayed.
func incompleteMeaning(ctx context.Context, result shell.Result) (string, error) {
	var gaps []map[string]any
	for _, gap := range result.CoverageGaps() {
		gaps = append(gaps, map[string]any{"relation": string(gap.Relation), "reason": string(gap.Reason)})
	}
	return guidance.RenderGuidance(ctx, "enrich/sqlite3-incomplete", map[string]any{
		"incomplete_evidence": result.IncompleteEvidence,
		"truncated_output":    result.OutputTruncated,
		"unresolved_calls":    result.UnresolvedCalls,
		"gaps":                gaps,
		"coverage_table":      result.CoverageTable,
	})
}

// incompleteReasons is the typed reasons as the status line's last field.
func incompleteReasons(result shell.Result) string {
	reasons := recordrelations.DistinctReasons(result.Coverage)
	if len(reasons) == 0 {
		return ""
	}
	return fmt.Sprintf(" records_incomplete_reason=%s", strings.Join(reasons, ","))
}

// databaseBroker is shared by managed command and Portable Python. It binds the
// records this invocation may read to every database it opens.
func databaseBroker(parent context.Context, tc tools.ToolContext, boundary *sandbox.Boundary, catalog *sourcecatalog.Catalog, memory *toolcontract.ProgramMemory, frame *workspace.Frame, parser *sourceparse.Parser, budget relation.Budget, execution string, allow bool) (shell.Broker, error) {
	base, err := sourceBroker(parent, tc, boundary, catalog, memory, frame, parser, budget, execution, allow)
	if err != nil {
		return nil, err
	}
	if tc.Host.BindRecords != nil {
		if err := tc.Host.BindRecords(parent, &tc); err != nil {
			return nil, workspace.Unreadable(err)
		}
	}
	resolveReach := func(ctx context.Context) (*recordrelations.Reach, error) {
		reach, err := recordaccess.Reach(ctx, tc, boundary)
		if errors.Is(err, recordaccess.ErrUnavailable) {
			return nil, workspace.ErrUnavailable
		}
		if err != nil {
			return nil, err
		}
		return &reach, nil
	}
	if _, err := resolveReach(parent); err != nil {
		return nil, err
	}
	incarnation := strconv.FormatInt(frame.Epoch(), 10)
	return workspace.BindRecords(base, resolveReach, func(entry workspace.Entry, reach *recordrelations.Reach) *recordrelations.Readers {
		if entry.Records() {
			if tc.Host.BindRecordReadersForReach == nil {
				return tc.Host.RecordReaders
			}
			var readers recordrelations.Readers
			if tc.Host.RecordReaders != nil {
				readers = *tc.Host.RecordReaders
			}
			tc.Host.BindRecordReadersForReach(tc, reach, &readers)
			return &readers
		}
		if tc.Host.RootRecordReaders == nil || entry.RootID() == "" {
			return nil
		}
		return tc.Host.RootRecordReaders(entry.RootID(), incarnation)
	})
}

// sourceBroker opens stored databases over the source graph, without records.
// It never derives an identity, view or storage decision from the guest
// environment.
func sourceBroker(parent context.Context, tc tools.ToolContext, boundary *sandbox.Boundary, catalog *sourcecatalog.Catalog, memory *toolcontract.ProgramMemory, frame *workspace.Frame, parser *sourceparse.Parser, budget relation.Budget, execution string, allow bool) (shell.Broker, error) {
	if boundary == nil || frame == nil || execution == "" || memory == nil || tc.Host.Databases != frame {
		return nil, workspace.ErrUnavailable
	}
	var syntax *graph.Cache
	if catalog != nil {
		syntax = catalog.Syntax
	}
	if syntax == nil {
		syntax = sourcecatalog.Process().Syntax
	}
	if syntax == nil {
		return nil, workspace.ErrUnavailable
	}
	digests, err := frame.DigestCache(budget)
	if err != nil {
		return nil, workspace.Unreadable(err)
	}
	attach := databaseAnalysis(parent, parser, frame)
	return frame.StoredBroker(projectpaths.DatabaseDir(tc), allow, func(ctx context.Context, key, rootID string) (relation.Source, io.Closer, error) {
		for _, r := range tc.Source.Roots {
			if r.ID != rootID || r.Outside {
				continue
			}
			dir, err := tools.CallerRootDir(tc, r)
			if err != nil {
				return nil, nil, workspace.Unreadable(err)
			}
			r.Path = dir
			scope, err := boundary.CompileReadScope(ctx, r.Path, tc.ProfileID())
			if err != nil {
				return nil, nil, workspace.Unreadable(err)
			}
			revisions := native.ExecutionRevisions{Boundary: boundary, Memory: memory}
			reads := revisions.InventorySources(tc, rootID, graph.MaxFileBytes, graph.MaxHeaderBytes)
			openText := databaseOpenText(revisions, tc)
			view := &survey.DatabaseView{IdentityValue: graph.Identity{RootID: key, Label: r.Label, SnapshotID: execution, Visibility: scope.Key}, Root: r, Tools: tc, Scope: scope, Catalog: catalog, Boundary: boundary, Memory: memory, Digests: digests, Capture: reads.Capture, Head: reads.Head, OpenTextFile: openText, PinnedAt: time.Now()}
			source := graph.NewScopedSource(syntax, view, parser, budget, attach)
			return source, databaseRelease(func() error { err := source.Close(); view.Close(); reads.Close(); return err }), nil
		}
		return nil, nil, workspace.ErrUnavailable
	})
}

// One invocation can acquire the same verified root more than once. Each
// root gets at most one flight group, with no retained tree or source data.
// Scope creation is lazy and only follows a validated lease. The typed
// identity fences policy and view changes independently of grammar version.
func databaseAnalysis(parent context.Context, parser *sourceparse.Parser, frame *workspace.Frame) func(context.Context, graph.Identity) (context.Context, error) {
	type cohort struct {
		id    graph.Identity
		scope context.Context
	}
	var mu sync.Mutex
	roots := make(map[string]cohort)
	for _, entry := range frame.Entries() {
		roots[entry.Key] = cohort{}
	}
	version := parser.Version()
	return func(child context.Context, id graph.Identity) (context.Context, error) {
		mu.Lock()
		defer mu.Unlock()
		current, visible := roots[id.RootID]
		if !visible || id.SnapshotID == "" || id.Visibility == "" || version != parser.Version() {
			return nil, graph.ErrRevoked
		}
		if current.scope == nil {
			current = cohort{id, parser.FreshScope(parent)}
			roots[id.RootID] = current
		}
		if current.id != id {
			return nil, graph.ErrRevoked
		}
		return repomap.AttachAnalysisScope(child, current.scope, version)
	}
}

// noteLimitedFiles records the files a completed invocation left out at the
// resource limit and whether any omission came from an unscoped read.
func noteLimitedFiles(limited *workspace.StatementLimits, result shell.Result) {
	if limited != nil && result.LimitedFiles > 0 {
		limited.Add(result.LimitedFiles, result.LimitedUnscoped)
	}
}
