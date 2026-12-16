package inject

import (
	"context"
	"encoding/json"
)

type watchRequestKey struct{}

// WatchRequest identifies one provider request across rendering and recovery.
type WatchRequest struct {
	AttemptID string `json:"attempt_id"`
	Iteration int    `json:"iteration"`
}

// WatchDestination names the model request a collect batch is reserved for.
// Key is the opaque replay identity. Attempt is zero when the render belongs
// to no provider turn attempt; recovery releases such reservations.
type WatchDestination struct {
	Key     string
	Attempt WatchRequest
}

func WithWatchRequest(ctx context.Context, request WatchRequest) context.Context {
	return context.WithValue(ctx, watchRequestKey{}, request)
}

// WatchDestinationFor returns the provider request carried by ctx, or a zero
// destination when ctx carries none.
func WatchDestinationFor(ctx context.Context) (WatchDestination, error) {
	request, ok := ctx.Value(watchRequestKey{}).(WatchRequest)
	if !ok || request.AttemptID == "" {
		return WatchDestination{}, nil
	}
	key, err := json.Marshal(request)
	if err != nil {
		return WatchDestination{}, err
	}
	return WatchDestination{Key: string(key), Attempt: request}, nil
}
