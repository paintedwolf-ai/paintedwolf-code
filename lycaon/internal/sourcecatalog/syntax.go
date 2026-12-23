package sourcecatalog

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
)

// defaultSyntaxByteBudget bounds the parsed files and summaries kept for all
// projects and readers together.
const defaultSyntaxByteBudget = 64 << 20

type syntaxBudget struct {
	mu   sync.Mutex
	left int64
}

func (b *syntaxBudget) Reserve(ctx context.Context, _ string, n int64) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if n < 0 || n > b.left {
		return nil, graph.ErrLimit
	}
	b.left -= n
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.left += n
	}, nil
}

func newSyntaxCache() *graph.Cache {
	return graph.NewCacheWithBudget(&syntaxBudget{left: defaultSyntaxByteBudget})
}
