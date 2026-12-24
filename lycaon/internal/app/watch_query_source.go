package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const databaseOperandPrefix = "$db/"

// watchSource is the set of managed databases one recipient reads now, opened
// from the same tool context an ordinary sqlite3 command would receive.
type watchSource struct {
	tools  tools.ToolContext
	broker shell.Broker
	budget projectpaths.DatabaseBudget
}

// openWatchSource builds the recipient's ordinary tool context and read-only
// broker, so record readers, reach and source views have one assembly.
func (b *serveBuilder) openWatchSource(ctx context.Context, route queryengine.RouteContext) (*watchSource, error) {
	if b.execution.Host == nil || b.execution.Host.Boundary == nil || b.sessions == nil || b.sessions.Manager == nil {
		return nil, fmt.Errorf("%w: database owners unavailable", queryengine.ErrAuthorityOutage)
	}
	sess, err := b.watchSession(ctx, route.SessionID)
	if err != nil {
		return nil, err
	}
	manager, profile := b.sessions.Manager, b.watchProfile(sess, route)
	worker := route.OwnerID != sess.ID
	if worker {
		ctx = workercontext.WithJob(ctx, route.OwnerID)
	}
	tc, err := manager.ToolContext.Build(ctx, sess, profile, inject.Machine{ProfileID: profile})
	if err != nil {
		return nil, watchAuthorityError("tool context", err)
	}
	if worker {
		tc.Identity.WorkerJobID = route.OwnerID
	}
	if tc, err = manager.Workers.Workspaces.Observe(ctx, sess, tc); err != nil {
		return nil, watchAuthorityError("worker workspace", err)
	}
	tc.Source.ReadOnly = true
	if tc.Host.Databases == nil {
		if manager.Workspace.DatabasesWithheld(ctx, sess, profile) {
			return nil, fmt.Errorf("%w: databases withheld", queryengine.ErrAuthorityRevoked)
		}
		return nil, fmt.Errorf("%w: databases unavailable", queryengine.ErrAuthorityOutage)
	}
	return newWatchSource(ctx, tc, b.execution.Host.Boundary)
}

// newWatchSource opens the read-only broker an ordinary command would use over
// one tool context's databases.
func newWatchSource(ctx context.Context, tc tools.ToolContext, boundary *sandbox.Boundary) (*watchSource, error) {
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	if err != nil {
		return nil, err
	}
	memory, err := toolcontract.NewProgramMemory(limits)
	if err != nil {
		return nil, err
	}
	source := &watchSource{tools: tc, budget: projectpaths.DatabaseBudget{Memory: memory}}
	frame := tc.Host.Databases
	execution := fmt.Sprintf("watch:%s@%d", frame.Namespace(), frame.Epoch())
	source.broker, err = toolhost.NewReadOnlyDatabaseBroker(source.scope(ctx), tc, boundary, sourcecatalog.Process(), memory, frame, sourceparse.New(), source.budget, execution)
	if err != nil {
		return nil, watchAuthorityError("database broker", err)
	}
	return source, nil
}

func (s *watchSource) scope(ctx context.Context) context.Context {
	return tools.SandboxScopeContext(ctx, s.tools)
}

// lease resolves an operand to its shell path and the identity of the exact
// database behind it. A replaced root or a new frame has another identity.
func (s *watchSource) lease(ctx context.Context, operand string) (path, identity string, err error) {
	entry, identity, err := s.entry(ctx, operand)
	if err != nil {
		return "", "", err
	}
	return filepath.Join(projectpaths.DatabaseDir(s.tools), entry.Name), identity, nil
}

func (s *watchSource) entry(ctx context.Context, operand string) (entry workspace.Entry, identity string, err error) {
	frame := s.tools.Host.Databases
	entry, err = frame.Lookup(strings.TrimPrefix(strings.TrimSpace(operand), databaseOperandPrefix))
	if errors.Is(err, shell.ErrUnknownName) {
		return entry, "", err
	}
	if err == nil {
		err = frame.Guard(s.scope(ctx), []string{entry.Key}, func() error { return nil })
	}
	if err != nil {
		return entry, "", fmt.Errorf("%w: database %q: %w", queryengine.ErrAuthorityOutage, operand, err)
	}
	return entry, fmt.Sprintf("%s/%s@%d", frame.Namespace(), entry.Key, frame.Epoch()), nil
}

// watchReader is one open statement connection over a recipient's databases.
type watchReader struct {
	*shell.Reader
	// attachments maps each operand to the identity it was opened under.
	attachments map[string]string
	// names maps each schema of the connection to its database's entry name.
	names map[string]string
	// roots maps each operand of a root database to its project root.
	roots map[string]string
	// ctx ends with workspace.ErrBusy when a writer needs one of the databases.
	ctx     context.Context
	release []func()
}

// Close ends the connection and then lets writers have its databases.
func (r *watchReader) Close() error {
	var err error
	if r.Reader != nil {
		err = r.Reader.Close()
	}
	for _, release := range r.release {
		release()
	}
	return err
}

// failure sorts a read's error. A read that gave way to a writer says nothing
// about the statement, whatever it returned, and runs again after the commit.
func (r *watchReader) failure(ctx context.Context, err error) error {
	if r != nil && errors.Is(context.Cause(r.ctx), workspace.ErrBusy) {
		return fmt.Errorf("%w: a writer has the database: %w", queryengine.ErrAuthorityOutage, workspace.ErrBusy)
	}
	if err == nil {
		return nil
	}
	return watchReadError(ctx, err)
}

// generation is the commit count of an open root database, by entry name.
func (r *watchReader) generation(database string) (int64, bool) {
	if r == nil {
		return 0, false
	}
	for alias, name := range r.names {
		if name == database {
			return r.Generation(alias)
		}
	}
	return 0, false
}

// read opens the main database and its attachments on one connection. It gives
// way to a writer of any of them, so a watch never makes a commit fail.
func (s *watchSource) read(ctx context.Context, database string, attached map[string]string) (_ *watchReader, err error) {
	out := &watchReader{attachments: map[string]string{}, names: map[string]string{}, roots: map[string]string{}, ctx: ctx}
	defer func() {
		if err != nil {
			err = out.failure(ctx, err)
			_ = out.Close()
		}
	}()
	aliases := make([]string, 0, len(attached))
	for alias := range attached {
		aliases = append(aliases, alias)
	}
	slices.Sort(aliases)
	path, err := s.observe(ctx, out, "main", database)
	if err != nil {
		return nil, err
	}
	paths := make([]string, len(aliases))
	for i, alias := range aliases {
		if paths[i], err = s.observe(ctx, out, alias, attached[alias]); err != nil {
			return nil, err
		}
	}
	out.Reader, err = shell.OpenReader(s.scope(out.ctx), shell.Invocation{Args: []string{path}, Broker: s.broker, Budget: s.budget, OperationID: "watch"})
	if err != nil {
		return nil, err
	}
	for i, alias := range aliases {
		cursor, err := out.Execute("ATTACH DATABASE ? AS "+quoteSQLIdent(alias), shell.Parameters{Positional: []any{paths[i]}})
		if err != nil {
			return nil, err
		}
		if err := cursor.Close(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// observe holds one database still for the reader and returns its shell path.
func (s *watchSource) observe(ctx context.Context, reader *watchReader, alias, operand string) (string, error) {
	entry, identity, err := s.entry(ctx, operand)
	if err != nil {
		return "", err
	}
	held, release, err := s.tools.Host.Databases.Observe(reader.ctx, entry)
	if err != nil {
		return "", err
	}
	reader.ctx = held
	reader.release = append(reader.release, release)
	reader.attachments[operand] = identity
	reader.names[strings.ToLower(alias)] = entry.Name
	if root := entry.RootID(); root != "" {
		reader.roots[operand] = root
	}
	return filepath.Join(projectpaths.DatabaseDir(s.tools), entry.Name), nil
}

func quoteSQLIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// watchSession reads the recipient, separating a deleted session from a store
// that cannot answer now.
func (b *serveBuilder) watchSession(ctx context.Context, sessionID string) (*wire.Session, error) {
	if b.storage.Sessions == nil || b.storage.Sessions.Sessions == nil {
		return nil, fmt.Errorf("%w: session store unavailable", queryengine.ErrAuthorityOutage)
	}
	sess, err := b.storage.Sessions.Sessions.Get(ctx, sessionID)
	if err != nil {
		return nil, watchAuthorityError("session", err)
	}
	if sess == nil || sess.ID != sessionID {
		return nil, queryengine.ErrAuthorityRevoked
	}
	return sess, nil
}

func (b *serveBuilder) watchProfile(sess *wire.Session, route queryengine.RouteContext) string {
	if sess.AgentType == "" && route.Role != "" {
		return route.Role
	}
	var agents profiles.AgentProfileResolver
	if b.agents.Registry != nil {
		agents = b.agents.Registry
	}
	return profiles.ResolveToolProfile(sess, agents, "")
}

// watchAuthorityError sorts an owner's failure into authority that is gone and
// authority that cannot be read now.
func watchAuthorityError(owner string, err error) error {
	kind := queryengine.ErrAuthorityOutage
	for _, gone := range []error{sql.ErrNoRows, sessionstore.ErrSessionNotFound, project.ErrNotFound, workerworkspace.ErrWorkerFinished, workerworkspace.ErrBranchUnclaimed} {
		if errors.Is(err, gone) {
			kind = queryengine.ErrAuthorityRevoked
		}
	}
	return fmt.Errorf("%w: %s: %w", kind, owner, err)
}

// watchReadError sorts a managed read's failure. A stale or interrupted read
// says nothing about the statement, so it is retried under fresh leases. A
// database that needs recovery is usable again after its next writer.
func watchReadError(ctx context.Context, err error) error {
	if evalErr := (*queryengine.EvalError)(nil); errors.As(err, &evalErr) || errors.Is(err, queryengine.ErrAuthorityOutage) || errors.Is(err, queryengine.ErrAuthorityRevoked) {
		return err
	}
	if errors.Is(err, shell.ErrUnknownName) {
		return fmt.Errorf("%w: %w", queryengine.ErrAuthorityRevoked, err)
	}
	kind := shell.Kind(err)
	if ctx.Err() != nil || kind == shell.Stale || kind == shell.Recovery || errors.Is(err, workspace.ErrStale) || errors.Is(err, workspace.ErrUnavailable) || errors.Is(err, workspace.ErrBusy) {
		return fmt.Errorf("%w: %w", queryengine.ErrAuthorityOutage, err)
	}
	if kind == shell.BudgetExceeded {
		return &queryengine.EvalError{Code: queryengine.EvalErrBudget, Message: err.Error()}
	}
	return &queryengine.EvalError{Code: queryengine.EvalErrSQLError, Message: err.Error()}
}
