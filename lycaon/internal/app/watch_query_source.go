package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sandbox"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
)

// watchSource is the set of managed databases one recipient reads now, opened
// from the same tool context an ordinary sqlite3 command would receive.
type watchSource struct {
	tools  tools.ToolContext
	broker shell.Broker
	budget projectpaths.DatabaseBudget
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
	frame := s.tools.Host.Databases
	entry, err := frame.Lookup(strings.TrimPrefix(strings.TrimSpace(operand), queryengine.DatabaseAddressPrefix))
	if errors.Is(err, shell.ErrUnknownName) {
		return "", "", err
	}
	if err == nil {
		err = frame.Guard(s.scope(ctx), []string{entry.Key}, func() error { return nil })
	}
	if err != nil {
		return "", "", fmt.Errorf("%w: database %q: %w", queryengine.ErrAuthorityOutage, operand, err)
	}
	return filepath.Join(projectpaths.DatabaseDir(s.tools), entry.Name), fmt.Sprintf("%s/%s@%d", frame.Namespace(), entry.Key, frame.Epoch()), nil
}

// watchReader is one open statement connection over a recipient's databases.
type watchReader struct {
	*shell.Reader
	// attachments maps each operand to the identity it was opened under.
	attachments map[string]string
}

// read opens the main database and its attachments on one connection.
func (s *watchSource) read(ctx context.Context, database string, attached map[string]string) (*watchReader, error) {
	path, identity, err := s.lease(ctx, database)
	if err != nil {
		return nil, err
	}
	reader, err := shell.OpenReader(s.scope(ctx), shell.Invocation{Args: []string{path}, Broker: s.broker, Budget: s.budget, OperationID: "watch"})
	if err != nil {
		return nil, err
	}
	out := &watchReader{Reader: reader, attachments: map[string]string{database: identity}}
	aliases := make([]string, 0, len(attached))
	for alias := range attached {
		aliases = append(aliases, alias)
	}
	slices.Sort(aliases)
	for _, alias := range aliases {
		if err := s.attach(ctx, out, alias, attached[alias]); err != nil {
			_ = reader.Close()
			return nil, err
		}
	}
	return out, nil
}

func (s *watchSource) attach(ctx context.Context, reader *watchReader, alias, operand string) error {
	path, identity, err := s.lease(ctx, operand)
	if err != nil {
		return err
	}
	cursor, err := reader.Execute("ATTACH DATABASE ? AS "+quoteSQLIdent(alias), shell.Parameters{Positional: []any{path}})
	if err != nil {
		return err
	}
	reader.attachments[operand] = identity
	return cursor.Close()
}

func quoteSQLIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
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
// says nothing about the statement, so it is retried under fresh leases.
func watchReadError(ctx context.Context, err error) error {
	if evalErr := (*queryengine.EvalError)(nil); errors.As(err, &evalErr) || errors.Is(err, queryengine.ErrAuthorityOutage) || errors.Is(err, queryengine.ErrAuthorityRevoked) {
		return err
	}
	if denied, ok := shell.RecordsDenied(err); ok {
		return fmt.Errorf("%w: %w", queryengine.ErrAuthorityRevoked, denied)
	}
	if errors.Is(err, shell.ErrUnknownName) {
		return fmt.Errorf("%w: %w", queryengine.ErrAuthorityRevoked, err)
	}
	kind := shell.Kind(err)
	if ctx.Err() != nil || kind == shell.Stale || errors.Is(err, workspace.ErrStale) || errors.Is(err, workspace.ErrUnavailable) || errors.Is(err, workspace.ErrBusy) {
		return fmt.Errorf("%w: %w", queryengine.ErrAuthorityOutage, err)
	}
	if kind == shell.BudgetExceeded {
		return &queryengine.EvalError{Code: queryengine.EvalErrBudget, Limit: shell.Limit(err), Message: err.Error()}
	}
	return &queryengine.EvalError{Code: queryengine.EvalErrSQLError, Message: err.Error()}
}
