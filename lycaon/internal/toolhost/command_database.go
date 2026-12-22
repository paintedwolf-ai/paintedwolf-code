package toolhost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"reflect"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/gitrelations"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/projectroot"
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
)

type databaseRelease func() error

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
		effects, err := boundary.CommandEffects(ctx, tc.ProfileID())
		if err != nil {
			return "", false
		}
		mutation, _ := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
		return commandmode.SelectDatabaseMode(bound, entry.Records() || tc.Source.AskMode || tc.Source.ReadOnly || !effects.Allows(mutation))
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
		mode, known := commandmode.SelectDatabaseMode(bound, entry.Records() || !scope.Writable)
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
					return toolcontract.ProducerResult{Terminal: toolcontract.ProducerRefused, Status: 2, EffectCertainty: toolcontract.NoEffect, StopCode: cause.Code}, cause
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
				in := shell.Invocation{Origin: origin, Args: args, Stdin: streams.Input, Stdout: output, Stderr: io.Discard, Broker: broker, Budget: budget, OperationID: execution}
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
				outcome := toolcontract.ProducerResult{Status: result.Status, Terminal: toolcontract.ProducerCompleted, Complete: !result.Partial() && err == nil, PublicationEligible: result.Status == 0 && err == nil && !result.Partial(), EffectCertainty: toolcontract.NoEffect}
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
					// Do not relay diagnostic text from saved or revoked inputs.
					_, err = fmt.Fprintf(streams.Error, "sqlite3: status=3 incomplete_evidence=%t truncated_output=%t%s\n", result.IncompleteEvidence, result.OutputTruncated, shell.UnresolvedNote(result.UnresolvedCalls))
				}
				return outcome, err
			}}, nil
	}}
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
	var rootReadersMu sync.Mutex
	rootReaders := map[string]*recordrelations.Readers{}
	base, err := frame.StoredBroker(projectpaths.DatabaseDir(tc), allow, func(ctx context.Context, key, rootID string) (relation.Source, io.Closer, error) {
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
			boundReaders := composeRootRecordReaders(tc, r, scope)
			rootReadersMu.Lock()
			rootReaders[key] = boundReaders
			rootReadersMu.Unlock()
			return source, databaseRelease(func() error {
				rootReadersMu.Lock()
				delete(rootReaders, key)
				rootReadersMu.Unlock()
				err := source.Close()
				view.Close()
				closeReads()
				return err
			}), nil
		}
		return nil, nil, workspace.ErrUnavailable
	})
	if err != nil {
		return nil, err
	}
	visibleRoots := make(map[string]bool, len(tc.Source.Roots))
	for _, r := range tc.Source.Roots {
		if !r.Outside && r.ID != "" {
			visibleRoots[r.ID] = true
		}
	}
	top := recordrelations.Topology{
		SessionID:    tc.Identity.SessionID,
		IsWorker:     tc.Source.WorkerBranchRoot != "",
		VisibleRoots: visibleRoots,
	}
	var reachPtr *recordrelations.Reach
	if reach, ok := boundary.RecordsReach(parent, tc.Identity.SessionID, tc.ProfileID(), nil, nil, top); ok {
		reachPtr = &reach
	}
	return &reachBroker{
		Broker:        base,
		reach:         reachPtr,
		readers:       tc.Host.RecordReaders,
		rootReadersMu: &rootReadersMu,
		rootReaders:   rootReaders,
	}, nil
}

type reachBroker struct {
	shell.Broker
	reach         *recordrelations.Reach
	readers       *recordrelations.Readers
	rootReadersMu *sync.Mutex
	rootReaders   map[string]*recordrelations.Readers
}

func (b *reachBroker) Open(ctx context.Context, operand string, readonly bool) (*shell.Lease, error) {
	lease, err := b.Broker.Open(ctx, operand, readonly)
	if err != nil {
		return nil, err
	}
	if b.reach != nil {
		lease.Reach = b.reach
	}
	if lease.RecordReaders == nil {
		if !lease.Records && b.rootReadersMu != nil {
			b.rootReadersMu.Lock()
			rr := b.rootReaders[lease.RootID]
			b.rootReadersMu.Unlock()
			if rr != nil {
				lease.RecordReaders = rr
			}
		}
		if lease.RecordReaders == nil && b.readers != nil {
			lease.RecordReaders = b.readers
		}
	}
	return lease, nil
}

// composeRootRecordReaders is the shared per-root reader composition point
// across session-level readers, root-scoped providers (tc.Host.RootRecordReaders),
// and the root's lazy Git relation reader.
func composeRootRecordReaders(tc tools.ToolContext, root projectroot.RootRef, scope sandbox.CompiledReadScope) *recordrelations.Readers {
	var out recordrelations.Readers
	if tc.Host.RecordReaders != nil {
		out = *tc.Host.RecordReaders
	}
	if tc.Host.RootRecordReaders != nil {
		if perRoot := tc.Host.RootRecordReaders(root.ID); perRoot != nil {
			mergeRecordReaders(&out, perRoot)
		}
	}
	// Resolve the actor's authoritative branch view: when the caller is a worker
	// session whose isolated worktree root is unavailable, refuse to silently
	// read the coordinator's physical HEAD by marking the view unavailable.
	rootDir := root.Path
	viewUnavailable := false
	if branch, err := tc.SourceBranch(root.ID); err != nil {
		viewUnavailable = true
	} else if branch.IsWorker() {
		workerRoot := strings.TrimSpace(tc.Source.WorkerBranchRoot)
		if workerRoot == "" {
			viewUnavailable = true
		} else if root.Label == "" {
			rootDir = workerRoot
		}
	}
	reader := gitrelations.NewReader(gitrelations.Config{
		RootID:          root.ID,
		RootDir:         rootDir,
		ViewUnavailable: viewUnavailable,
		PathVisible: func(rel string) bool {
			if !fs.ValidPath(rel) || rel == "." || strings.Contains(rel, "\\") {
				return false
			}
			if scope.Filter == nil {
				return true
			}
			for i, r := range rel {
				if r == '/' && !scope.Filter(rel[:i], true) {
					return false
				}
			}
			return scope.Filter(rel, false)
		},
		DraftPaths: func(ctx context.Context) (map[string]bool, error) {
			docs, ok := tools.ProjectDocuments(tc)
			if !ok {
				return nil, nil
			}
			branch, err := tc.SourceBranch(root.ID)
			if err != nil {
				return nil, err
			}
			drafts := map[string]bool{}
			err = docs.VisitUnsavedDocuments(ctx, tc.Identity.ProjectID, branch, root.ID, "", true, func(state tools.EditorDocumentState) error {
				if state.RootID != root.ID || state.ID == "" || !fs.ValidPath(state.Path) || strings.Contains(state.Path, "\\") {
					return nil
				}
				drafts[state.Path] = true
				return ctx.Err()
			})
			return drafts, err
		},
	})
	var gitOnly recordrelations.Readers
	reader.Bind(&gitOnly)
	fillNilRecordReaders(&out, &gitOnly)
	return &out
}

func mergeRecordReaders(dst, src *recordrelations.Readers) {
	dv, sv := reflect.ValueOf(dst).Elem(), reflect.ValueOf(src).Elem()
	for i := range dv.NumField() {
		if !sv.Field(i).IsNil() {
			dv.Field(i).Set(sv.Field(i))
		}
	}
}

func fillNilRecordReaders(dst, fallback *recordrelations.Readers) {
	dv, fv := reflect.ValueOf(dst).Elem(), reflect.ValueOf(fallback).Elem()
	for i := range dv.NumField() {
		if dv.Field(i).IsNil() && !fv.Field(i).IsNil() {
			dv.Field(i).Set(fv.Field(i))
		}
	}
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
