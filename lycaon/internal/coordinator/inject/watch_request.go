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

func WithWatchRequest(ctx context.Context, request WatchRequest) context.Context {
	return context.WithValue(ctx, watchRequestKey{}, request)
}

func WatchRequestKey(ctx context.Context) string {
	request, ok := ctx.Value(watchRequestKey{}).(WatchRequest)
	if !ok || request.AttemptID == "" {
		return ""
	}
	key, _ := json.Marshal(request)
	return string(key)
}
