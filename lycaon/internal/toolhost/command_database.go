package toolhost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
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
)

type databaseRelease func() error

// commandBroker reads an attached database's name as the command reads its
// own operand, so every spelling of one database reaches the same entry.
type commandBroker struct {
	shell.Broker
	paths *projectpaths.ProgramPaths
}

func (b commandBroker) Open(ctx context.Context, operand string, readonly bool) (*shell.Lease, error) {
	path, _, err := projectpaths.DatabaseOperand(b.paths, operand)
	if err != nil {
		return nil, err
	}
	return b.Broker.Open(ctx, path, readonly)
}

func (f databaseRelease) Close() error { return f() }

func databaseOperation(boundary *sandbox.Boundary, catalog *sourcecatalog.Catalog, memory *toolcontract.ProgramMemory, root *projectpaths.ProgramPaths) command.NativeOperation {
	return command.NativeOperation{Tool: "sqlite3", ClosedForms: true, SelectMode: func(ctx context.Context, args commandprogram.Fields) (string, bool) {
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
		if _, err := boundary.CommandEffects(ctx, tc.ProfileID()); err != nil {
			return "", false
		}
		return commandmode.SelectModeUnder(spec, bound, entry.Records() || !databaseWrites(ctx, boundary, tc))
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
			return command.NativePrepared{}, DatabaseStop(kind, err, shell.Result{})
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
		mode, known := commandmode.SelectModeUnder(spec, bound, entry.Records() || !scope.Writable)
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
				allow := mode == "session" && !tc.Source.ReadOnly && !tc.Source.AskMode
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
				// Where evidence was incomplete, output stopped or a partial
				// change committed, one typed line per statement.
				var evidence strings.Builder
				in := shell.Invocation{Origin: origin, Args: args, Stdin: streams.Input, Stdout: output, Stderr: &evidence, Broker: commandBroker{Broker: broker, paths: paths}, Budget: budget, OperationID: execution}
				reviews, err := databaseReviews(tc, entry, broker, native.ExecutionRevisions{Boundary: boundary, Memory: memory}, allow && !opts.ReadOnly, "command")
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
				gate.Finish(ctx, result, err)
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
					if relation, ok := shell.Discovery(err); ok && scope.Standalone && !result.Partial() && len(result.Commits) == 0 {
						cause.DatabaseDiscovery = func(ctx context.Context, session, profile string) (string, string) {
							if session == "" || session != tc.Identity.SessionID || profile != tc.ProfileID() || check(ctx) != nil {
								return "", ""
							}
							// The standing prompt spells the database with this same word.
							operand, _, _ := frame.Operand(entry.RootID(), entry.Label)
							if operand == "" {
								return "", ""
							}
							return operand, relation
						}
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
					if _, err := io.WriteString(streams.Error, evidence.String()); err != nil {
						return outcome, err
					}
					_, err = fmt.Fprintf(streams.Error, "sqlite3: status=3 incomplete_evidence=%t truncated_output=%t%s\n%s\n", result.IncompleteEvidence, result.OutputTruncated, shell.EvidenceNote(result.UnresolvedCalls, result.LimitedFiles), meaning)
				}
				noteLimitedFiles(tc.Effects.DatabaseLimits, result)
				return outcome, err
			}}, nil
	}}
}

// incompleteMeaning renders the pack's explanation of the typed status 3
// fields. Diagnostic text from saved or revoked inputs is never relayed.
func incompleteMeaning(ctx context.Context, result shell.Result) (string, error) {
	return guidance.RenderGuidance(ctx, "enrich/sqlite3-incomplete", map[string]any{
		"incomplete_evidence": result.IncompleteEvidence,
		"truncated_output":    result.OutputTruncated,
		"unresolved_calls":    result.UnresolvedCalls,
	})
}

// databaseBroker is shared by managed command and Portable Python. It never
// derives an identity, view or storage decision from the guest environment.
func databaseBroker(parent context.Context, tc tools.ToolContext, boundary *sandbox.Boundary, catalog *sourcecatalog.Catalog, memory *toolcontract.ProgramMemory, frame *workspace.Frame, parser *sourceparse.Parser, budget relation.Budget, execution string, allow bool) (shell.Broker, error) {
	if frame == nil || execution == "" || memory == nil || tc.Host.Databases != frame {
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
			view := &survey.DatabaseView{IdentityValue: graph.Identity{RootID: key, Label: r.Label, SnapshotID: execution, Visibility: scope.Key}, Root: r, Tools: tc, Scope: scope, Catalog: catalog, Boundary: boundary, Memory: memory, Capture: capture}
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
