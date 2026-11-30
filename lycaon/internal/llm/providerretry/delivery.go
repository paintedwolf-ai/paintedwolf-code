package providerretry

import (
	"context"
	"sync"
	"time"
)

// DeliveryProgress describes HTTP attempts observed within a logical request.
type DeliveryProgress struct {
	Attempts int
	Writes   int
	Elapsed  time.Duration
}

type deliveryBudget struct {
	start    time.Time
	mu       sync.Mutex
	progress DeliveryProgress
}

type deliveryBudgetKey struct{}

// WithDeliveryBudget shares transport accounting across capacity reopens.
func WithDeliveryBudget(ctx context.Context) context.Context {
	return context.WithValue(ctx, deliveryBudgetKey{}, &deliveryBudget{start: time.Now()})
}

func requestDeliveryBudget(ctx context.Context) *deliveryBudget {
	if b, ok := ctx.Value(deliveryBudgetKey{}).(*deliveryBudget); ok {
		return b
	}
	return &deliveryBudget{start: time.Now()}
}

func (b *deliveryBudget) observe(delivered bool) DeliveryProgress {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.progress.Attempts++
	if delivered {
		b.progress.Writes++
	}
	b.progress.Elapsed = time.Since(b.start)
	return b.progress
}
