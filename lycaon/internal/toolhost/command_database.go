package toolhost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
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
	kind := recordrelations.RootDatabase
	if entry.Records() {
		kind = recordrelations.RecordsDatabase
	}
	return recordTarget{kind: kind, operand: operand, rootID: entry.RootID()}
}

func (t recordTarget) directQuery(rel recordrelations.Relation) string {
	return shell.DirectRecordQuery(rel, t.kind, t.operand)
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
			DirectQuery:  target.directQuery(rel),
			RootID:       target.rootID,
			Sink:         sink,
			Pipe:         pipe,
		})
	}
	for _, u := range result.UncreditedRecordReads {
		read := tools.UncreditedRecordRead{Relation: u.Relation, EvidenceKind: u.EvidenceKind, Reason: u.Reason}
		if rel, ok := recordrelations.Lookup(u.Relation); ok {
			target := frameRecordTarget(frame, u.Root)
			read.DirectQuery, read.RootID = target.directQuery(rel), target.rootID
		}
		out.AddUncreditedRecordRead(read)
	}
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

func databaseOperation(boundary *sandbox.Boundary, catalog *sourcecatalog.Catalog, memory *toolcontract.ProgramMemory, root *projectpaths.ProgramPaths, copyState *shell.CopyState) command.NativeOperation {
	return command.NativeOperation{Tool: "sqlite3", ClosedForms: true, SelectMode: func(ctx context.Context, args commandprogram.Fields) (string, bool) {
		return selectDatabaseOperationMode(ctx, boundary, root, args)
	}, Prepare: func(ctx context.Context, paths *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
		args := request.Argv.Values()[1:]
		opts, err := shell.Parse(args)
		if err != nil {
			return command.NativePrepared{}, DatabaseStop(shell.Unsupported, err, shell.Result{})
		}
		path, entry, err := projectpaths.DatabaseOperand(paths, opts.Operand)
		if err != nil {
			// An operand that names no database in this view says nothing
			// about any bound database.
			kind := shell.Stale
			if errors.Is(err, shell.ErrUnknownName) {
				kind = shell.UnknownName
			}
			stop := DatabaseStop(kind, err, shell.Result{})
			if kind == shell.UnknownName {
				stop.DatabaseRecovery = projectpaths.DatabaseRecovery(paths.ToolContext(), boundary, nil, "")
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
		args[len(args)-len(opts.Statements)-1] = path
		check := func(ctx context.Context) error {
			return frame.Guard(ctx, []string{entry.Key}, func() error { return nil })
		}
		// Only a resolved, argv-supplied batch gets local detection reach.
		// Stdin is still deferred at policy evaluation. Persistent statements
		// on either path always go through the database write gate at step time.
		var proof toolcontract.DatabaseBatch
		if len(opts.Statements) > 0 {
			if err := check(ctx); err != nil {
				return command.NativePrepared{}, DatabaseStop(shell.Stale, err, shell.Result{})
			}
			proof = toolcontract.BoundDatabaseBatch(request.Invocation.Identity.ExecutionID, request.Argv.Values())
		}
		return command.NativePrepared{DatabaseBatch: proof, Mode: mode, Review: bound.Review("sqlite3"), CheckAdmission: check,
			Invoke: func(ctx context.Context, tc tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
				fail := func(cause *toolrejection.ToolReject) (toolcontract.ProducerResult, error) {
					return toolcontract.ProducerResult{Terminal: toolcontract.ProducerRefused, Status: 2, EffectCertainty: toolcontract.EffectNone, StopCode: cause.Code}, cause
				}
				if tc.Host.Databases == nil || tc.Host.Databases.Namespace() != frame.Namespace() {
					return fail(DatabaseStop(shell.Stale, workspace.ErrUnavailable, shell.Result{}))
				}
				if err := check(ctx); err != nil {
					return fail(DatabaseStop(shell.Stale, err, shell.Result{}))
				}
				budget := projectpaths.DatabaseBudget{Memory: memory}
				parser := sourceparse.New()
				execution := request.Invocation.Identity.ExecutionID
				// A session mutation uses the profile effect ceiling and live
				// root lease. Product-file scopes apply at source publication.
				allow := mode == "session" && !recordsScoped && !tc.Source.ReadOnly && !tc.Source.AskMode
				broker, err := databaseBroker(ctx, tc, boundary, catalog, memory, frame, parser, budget, execution, allow)
				if err != nil {
					return fail(DatabaseStop(shell.Stale, err, shell.Result{}))
				}
				output := &databaseOutput{sink: streams.Output}
				identity := tc.Identity
				origin := relation.Origin{SessionID: identity.SessionID, Agent: identity.Agent, Turn: identity.UserTurn, MessageID: identity.MessageID, ToolCallID: identity.ToolCallID}
				if parent := root.ToolContext().Invocation; parent.SessionID == origin.SessionID && parent.ToolCallID == origin.ToolCallID && parent.MessageID != "" {
					origin.MessageID = parent.MessageID
				}
				in := shell.Invocation{Origin: origin, Args: args, Stdin: streams.Input, Stdout: output, Stderr: io.Discard, Broker: broker, Budget: budget, OperationID: execution, CopyState: copyState}
				reviews, err := databaseReviews(tc, entry, broker, native.ExecutionRevisions{Boundary: boundary, Memory: memory}, allow && !opts.ReadOnly)
				if err != nil {
					return fail(DatabaseStop(shell.Stale, err, shell.Result{}))
				}
				defer reviews.Close()
				in.Previews = reviews
				gate := frame.WriteGate(entry, args)
				in.AdmitWrite = func(ctx context.Context, w shell.Write) error {
					if !allow || opts.ReadOnly || w.RootID != entry.Key || w.Digest == "" {
						return workspace.ErrUnavailable
					}
					if err := check(ctx); err != nil {
						return err
					}
					return gate.Admit(ctx, w)
				}
				result, err := shell.Run(ctx, in)
				if result.Untrusted {
					command.MarkUntrustedOutput(ctx)
				}
				gate.Finish(ctx, result, err)
				sink, pipe := tools.RecordSinkFromContext(ctx)
				recordDatabaseReads(tc.Effects.Out, frame, result, sink, pipe)
				outcome := toolcontract.ProducerResult{Status: result.Status, Terminal: toolcontract.ProducerCompleted, Complete: !result.Partial() && err == nil, PublicationEligible: result.Status == 0 && err == nil && !result.Partial(), EffectCertainty: toolcontract.EffectNone}
				if n := len(result.Commits); n != 0 {
					receipt := result.Commits[n-1]
					outcome.EffectCertainty = toolcontract.EffectCompleted
					outcome.Evidence = toolcontract.OperationEvidence{Owner: spec.Owner, OwnerRef: execution, Kind: "session-database", EvidenceRef: fmt.Sprintf("%s/%d/%d", receipt.OperationID, receipt.Ordinal, receipt.Generation)}
				}
				if shell.Kind(err) == shell.Uncertain {
					outcome.EffectCertainty = toolcontract.EffectUnknown
				}
				if ctx.Err() != nil {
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
					reason := shell.Kind(err)
					cause := DatabaseStop(reason, err, result)
					if reason == shell.ReviewDenied && gate.Challenged() {
						cause.Data["database_review"] = true
					}
					// Recovery is attached only where it cannot replay or extend an
					// earlier committed write: either the stop kind's recovery is safe
					// after commits, or the invocation is standalone, complete, and has
					// no commits.
					if relation, ok := shell.RecoveryTarget(reason, err); ok && (reason.RecoverySafeAfterCommit() || (scope.Standalone && !result.Partial() && len(result.Commits) == 0)) {
						cause.DatabaseRecovery = projectpaths.DatabaseRecovery(tc, boundary, &entry, relation)
					}
					outcome.Terminal = toolcontract.ProducerRefused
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
				return outcome, err
			}}, nil
	}}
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
	return " records_incomplete_reason=" + strings.Join(reasons, ",")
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
			return nil, err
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
		reach.AdmitAsk = tc.Host.RecordsAdmitAsk
		reach.Ask = tc.Host.RecordsAskDecision
		return &reach, nil
	}
	if _, err := resolveReach(parent); err != nil {
		return nil, err
	}
	incarnation := strconv.FormatInt(frame.Epoch(), 10)
	return workspace.BindRecords(base, resolveReach, func(entry workspace.Entry) *recordrelations.Readers {
		if entry.Records() {
			return tc.Host.RecordReaders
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
	retained, err := databaseCacheBudget()
	if err != nil {
		return nil, err
	}
	cache, err := frame.SyntaxCache(retained)
	if err != nil {
		return nil, err
	}
	attach := databaseAnalysis(parent, parser, frame)
	return frame.StoredBroker(projectpaths.DatabaseDir(tc), allow, func(ctx context.Context, key, rootID string) (relation.Source, io.Closer, error) {
		for _, r := range tc.Source.Roots {
			if r.ID != rootID || r.Outside {
				continue
			}
			dir, err := tools.CallerRootDir(tc, r)
			if err != nil {
				return nil, nil, workspace.ErrUnavailable
			}
			r.Path = dir
			scope, err := boundary.CompileReadScope(ctx, r.Path, tc.ProfileID())
			if err != nil {
				return nil, nil, workspace.ErrUnavailable
			}
			revisions := native.ExecutionRevisions{Boundary: boundary, Memory: memory}
			capture, closeReads := revisions.InventorySources(tc, rootID)
			view := &survey.DatabaseView{IdentityValue: graph.Identity{RootID: key, Label: r.Label, SnapshotID: execution, Visibility: scope.Key}, Root: r, Tools: tc, Scope: scope, Catalog: catalog, Boundary: boundary, Memory: memory, Capture: capture, PinnedAt: time.Now()}
			source := graph.NewScopedSource(cache, view, parser, budget, attach)
			return source, databaseRelease(func() error { err := source.Close(); view.Close(); closeReads(); return err }), nil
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
		owner context.Context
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
		if current.owner == nil {
			current = cohort{id, parser.FreshScope(parent)}
			roots[id.RootID] = current
		}
		if current.id != id {
			return nil, graph.ErrRevoked
		}
		return repomap.AttachAnalysisScope(child, current.owner, version)
	}
}

// This account caps retained syntax across all open sessions. Source capture,
// parsing scratch and statement buffers use each invocation's working account.
var databaseCacheBudget = sync.OnceValues(func() (relation.Budget, error) {
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	if err != nil {
		return nil, err
	}
	m, err := toolcontract.NewProgramMemory(limits)
	if err != nil {
		return nil, err
	}
	return projectpaths.DatabaseBudget{Memory: m}, nil
})
