package toolpolicy

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
)

type (
	coordinatorTurnFrameContextKey struct{}
	coordinatorSurfaceContextKey   struct{}
	projectRootCountContextKey     struct{}
)

// WithCoordinatorTurnFrame binds one coordinator frame to a request.
func WithCoordinatorTurnFrame(ctx context.Context, frame *inject.CoordinatorTurnFrame) context.Context {
	return context.WithValue(ctx, coordinatorTurnFrameContextKey{}, frame)
}

// WithProjectRootCount binds a pre-read project root count without installing a
// synthetic coordinator turn frame. A full CoordinatorTurnFrame takes precedence
// when present.
func WithProjectRootCount(ctx context.Context, count int) context.Context {
	return context.WithValue(ctx, projectRootCountContextKey{}, count)
}

// WithCoordinatorSurface binds the active coordinator surface ID to a tool listing context.
func WithCoordinatorSurface(ctx context.Context, surfaceID string) context.Context {
	surfaceID = strings.TrimSpace(surfaceID)
	if surfaceID == "" {
		return ctx
	}
	return context.WithValue(ctx, coordinatorSurfaceContextKey{}, surfaceID)
}

func coordinatorSurfaceFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	surfaceID, _ := ctx.Value(coordinatorSurfaceContextKey{}).(string)
	return strings.TrimSpace(surfaceID)
}

func coordinatorTurnFrameFromContext(ctx context.Context) (*inject.CoordinatorTurnFrame, bool) {
	if ctx == nil {
		return nil, false
	}
	frame, ok := ctx.Value(coordinatorTurnFrameContextKey{}).(*inject.CoordinatorTurnFrame)
	return frame, ok && frame != nil
}

// ProjectRootCountFromContext returns a pre-read project root count from either
// a bound CoordinatorTurnFrame (taking precedence) or WithProjectRootCount.
func ProjectRootCountFromContext(ctx context.Context) (int, bool) {
	if ctx == nil {
		return 0, false
	}
	if frame, ok := coordinatorTurnFrameFromContext(ctx); ok {
		return frame.ProjectRootCount, true
	}
	count, ok := ctx.Value(projectRootCountContextKey{}).(int)
	return count, ok
}
