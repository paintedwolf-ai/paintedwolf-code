package workspace_test

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

type testBudget struct{ held int64 }

func (o *testBudget) Reserve(ctx context.Context, root string, n int64) (func(), error) {
	if n <= 0 || o.held+n > 256<<20 {
		return nil, errors.New("budget")
	}
	o.held += n
	return func() { o.held -= n }, nil
}

func operand(t *testing.T, f *workspace.Frame, entry workspace.Entry, budget relation.Budget, write bool) (shell.Invocation, error) {
	t.Helper()
	dir := t.TempDir()
	b, err := f.StoredBroker(dir, write, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return fakeSource{}, closer(func() error { return nil }), nil
	})
	return shell.Invocation{Args: []string{filepath.Join(dir, entry.Name)}, Budget: budget, Broker: b}, err
}
