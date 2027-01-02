package shell

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/graphsql"
)

// CodeWriteHost enables writable code tables (lines, definitions, files) for
// one session. Nil leaves every code table read-only.
type CodeWriteHost struct {
	// Commit is invoked at SQL transaction COMMIT with the staged code edits
	// in statement order. Branch 3 wires this to the host file-edit pipeline.
	Commit func(ctx context.Context, edits []graphsql.CodeEdit) error
	// Unmatched is told of each code-table write statement that succeeded and
	// matched no row.
	Unmatched func(context.Context, UnmatchedCodeWrite)
}

// UnmatchedCodeWrite is a code-table write statement that succeeded and
// matched no row.
type UnmatchedCodeWrite struct {
	ID     string
	Table  string
	Form   admit.CodeWriteForm
	Staged bool
}

// bindCodeWrites binds writable code tables on the graph module and returns
// the admit policy map when the session is writable and non-records.
func bindCodeWrites(host *CodeWriteHost, module *graphsql.Module, main *Lease, readonly bool) map[string]admit.CodeWriteSpec {
	if host == nil || readonly || main.Records {
		return nil
	}
	specs := admit.DefaultWritableCode()
	module.BindWritable("main", specs)
	return specs
}

func mixedTransactionErr() error {
	return classify(Admission, admit.MixedTransactionRefusal())
}

// beginCodeWrites prepares graphsql statement staging before a code-table DML
// statement runs. It refuses mixing code-table edits with persistent saved-table
// writes in the same SQL transaction.
func (s *session) beginCodeWrites(p *admit.Plan) error {
	if !p.HasCodeWrites() {
		return nil
	}
	if s.store.tx.dirty {
		return mixedTransactionErr()
	}
	written := map[string]map[string]bool{}
	for o, cols := range p.CodeWriteCols {
		written[o.Name] = cols
	}
	s.module.SetStatement(graphsql.StatementWrite{Form: p.CodeForm, Columns: written})
	s.module.BeginStatementWrite()
	return nil
}

// endCodeWrites commits or rolls back the statement-level code edit snapshot
// and reports 0-matched-rows statements when configured.
func (s *session) endCodeWrites(ctx context.Context, p *admit.Plan, auto bool, failed error) error {
	if !p.HasCodeWrites() {
		return failed
	}
	s.module.SetStatement(graphsql.StatementWrite{})
	switch {
	case failed == nil:
		s.module.CommitStatementWrite()
		if s.store.in.Code != nil && s.store.in.Code.Unmatched != nil && s.module.StatementRows() == 0 {
			for o := range p.CodeWrites {
				s.store.in.Code.Unmatched(ctx, UnmatchedCodeWrite{
					ID:     fmt.Sprintf("%s/%d", s.store.in.OperationID, s.statements),
					Table:  o.Name,
					Form:   p.CodeForm,
					Staged: s.module.HasStagedEdits(),
				})
			}
		}
	case auto:
		return s.takeBack(ctx, failed)
	default:
		s.module.RollbackStatementWrite()
	}
	return failed
}
